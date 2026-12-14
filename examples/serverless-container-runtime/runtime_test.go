package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	linux "github.com/goccy/go-linux"
)

// The tests build Next.js apps in machines: about a minute a build, so
// the tests that build run in parallel. They need the network once, for
// the image and the toolchain, which are kept for the next run (the
// toolchain in the user's cache directory, or SPACES_TEST_TOOLCHAIN).

// testEnv is the image and the toolchain, made once for every test.
var testEnv = sync.OnceValues(func() (*testShared, error) {
	ctx := context.Background()
	image, err := openImage(ctx)
	if err != nil {
		return nil, err
	}
	root := os.Getenv("SPACES_TEST_TOOLCHAIN")
	if root == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		root = filepath.Join(cache, "go-linux-serverless-container-runtime-test")
	}
	modules, err := prepareToolchain(ctx, root, image, cpuConfig(defaultJIT))
	if err != nil {
		return nil, err
	}
	toolchain, err := linux.OpenHostDir(modules)
	if err != nil {
		return nil, err
	}
	return &testShared{image: image, toolchain: toolchain}, nil
})

type testShared struct {
	image     linux.Image
	toolchain *linux.HostDir
}

func newTestRuntime(t *testing.T, dir string) (*runtime, *httptest.Server) {
	t.Helper()
	env, err := testEnv()
	if err != nil {
		t.Fatal(err)
	}
	rt, err := openRuntime(dir, env.image, cpuConfig(defaultJIT), env.toolchain)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(newServer(rt, nil, "localhost"))
	t.Cleanup(func() {
		srv.Close()
		rt.Close()
	})
	return rt, srv
}

// booksAPI is a route of the test app: the example page's books, as
// JSON, for the tests to read and change.
const booksAPI = `import { DatabaseSync } from "node:sqlite";

export const dynamic = "force-dynamic";

const db = new DatabaseSync("/data/app.db");
db.exec("CREATE TABLE IF NOT EXISTS books (id INTEGER PRIMARY KEY AUTOINCREMENT, title TEXT NOT NULL, pages INTEGER NOT NULL DEFAULT 0, read INTEGER NOT NULL DEFAULT 0)");

export function GET() {
  const books = db.prepare("SELECT id, title, pages, read FROM books ORDER BY id").all();
  return Response.json(books.map((book) => ({ ...book, read: book.read === 1 })));
}

export async function POST(request) {
  const book = await request.json();
  const result = db.prepare("INSERT INTO books (title, pages) VALUES (?, ?)").run(String(book.title), Number(book.pages) || 0);
  return Response.json({ id: Number(result.lastInsertRowid) }, { status: 201 });
}
`

// testApp is a page with booksAPI.
func testApp(page string) program {
	return program{"page.jsx": page, "api/books/route.js": booksAPI}
}

// deployed is a space whose app is the example page with booksAPI.
func deployed(t *testing.T, rt *runtime) *space {
	t.Helper()
	s, err := rt.create("a reading list")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.deploy(context.Background(), testApp(examplePage), nil); err != nil {
		t.Fatal(err)
	}
	return s
}

// call sends a request to the space's app, as a browser at
// http://ID.localhost/ does.
func call(t *testing.T, srv *httptest.Server, s *space, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Host = s.id + ".localhost"
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	if err := errors.Join(err, resp.Body.Close()); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(data)
}

type book struct {
	ID    int    `json:"id"`
	Title string `json:"title"`
	Pages int    `json:"pages"`
	Read  bool   `json:"read"`
}

func books(t *testing.T, srv *httptest.Server, s *space) []book {
	t.Helper()
	code, body := call(t, srv, s, http.MethodGet, "/api/books", "")
	if code != http.StatusOK {
		t.Fatalf("GET /api/books: %d %s", code, body)
	}
	var list []book
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("GET /api/books: %v: %s", err, body)
	}
	return list
}

func addBook(t *testing.T, srv *httptest.Server, s *space, title string) {
	t.Helper()
	code, body := call(t, srv, s, http.MethodPost, "/api/books", fmt.Sprintf(`{"title": %q, "pages": 100}`, title))
	if code != http.StatusCreated {
		t.Fatalf("POST /api/books: %d %s", code, body)
	}
}

func titles(list []book) string {
	var names []string
	for _, b := range list {
		names = append(names, b.Title)
	}
	return strings.Join(names, ",")
}

func sleepNow(t *testing.T, s *space) {
	t.Helper()
	s.sleepIfIdle(0)
	if s.statusNow().Running {
		t.Fatal("the app's machine still runs after sleepIfIdle")
	}
}

// Every change is saved before its answer: the machine is closed with
// nothing more to save, and the next request restores the last change.
func TestEveryChangeIsSavedAndWakesFromItsSnapshot(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	if gen := s.statusNow().Generation; gen != 1 {
		t.Fatalf("generation after the deployment: %d, want 1", gen)
	}
	if _, page := call(t, srv, s, http.MethodGet, "/", ""); !strings.Contains(page, "Reading list") {
		t.Fatal("the app does not serve its page")
	}
	addBook(t, srv, s, "first")
	// Changes at once are saved one after the other.
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() { addBook(t, srv, s, fmt.Sprintf("concurrent-%d", i)) })
	}
	wg.Wait()
	// A request that changes nothing is not saved.
	books(t, srv, s)
	st := s.statusNow()
	if st.Generation != 6 || st.Saves != 6 {
		t.Fatalf("generation %d, saves %d after 5 changes; want 6 and 6", st.Generation, st.Saves)
	}
	if st.LastSave == nil || st.LastSave.Bytes == 0 {
		t.Fatalf("last save: %+v", st.LastSave)
	}

	sleepNow(t, s)
	got := books(t, srv, s)
	if len(got) != 5 || got[0].Title != "first" {
		t.Fatalf("after waking: %s, want first and 4 more", titles(got))
	}
	st = s.statusNow()
	if st.LastWake == nil || st.LastWake.From != fromSnapshot {
		t.Fatalf("last wake: %+v, want one from the snapshot", st.LastWake)
	}
	// Only the current generation is kept.
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	var dirs []string
	for _, e := range entries {
		if e.IsDir() {
			dirs = append(dirs, e.Name())
		}
	}
	if len(dirs) != 1 || dirs[0] != filepath.Base(s.genDir(6)) {
		t.Fatalf("generations on disk: %v, want only %s", dirs, filepath.Base(s.genDir(6)))
	}
}

// A snapshot that cannot be restored (another kernel wrote it, or it is
// damaged) does not lose the app: it is built and started from the
// generation's program and data, and saved again.
func TestWakeFromFilesWhenTheSnapshotCannotBeRestored(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	addBook(t, srv, s, "kept")
	sleepNow(t, s)
	if err := os.WriteFile(filepath.Join(s.genDir(2), snapshotFile), []byte("not a snapshot"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := books(t, srv, s); titles(got) != "kept" {
		t.Fatalf("after waking from the files: %q, want kept", titles(got))
	}
	st := s.statusNow()
	if st.LastWake == nil || st.LastWake.From != fromFiles || st.Generation != 3 {
		t.Fatalf("last wake %+v, generation %d; want one from the files and generation 3", st.LastWake, st.Generation)
	}
	// The generation saved after the start is a snapshot again.
	sleepNow(t, s)
	books(t, srv, s)
	if st := s.statusNow(); st.LastWake.From != fromSnapshot {
		t.Fatalf("second wake: %+v, want one from the snapshot", st.LastWake)
	}
}

// A change whose save fails is answered with an error and undone: the
// app goes back to the last generation saved.
func TestAChangeThatIsNotSavedIsUndone(t *testing.T) {
	t.Parallel()
	if os.Geteuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	addBook(t, srv, s, "saved")
	// No generation directory can be made: the save fails.
	if err := os.Chmod(s.dir, 0o555); err != nil {
		t.Fatal(err)
	}
	code, body := call(t, srv, s, http.MethodPost, "/api/books", `{"title": "lost", "pages": 1}`)
	if err := os.Chmod(s.dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if code != http.StatusBadGateway {
		t.Fatalf("POST whose save failed: %d %s, want 502", code, body)
	}
	if s.statusNow().Running {
		t.Fatal("the machine with the unsaved change still runs")
	}
	if got := books(t, srv, s); titles(got) != "saved" {
		t.Fatalf("after the failed save: %q, want saved", titles(got))
	}
}

// A program that does not build leaves the app as it was, and the
// build's errors are its problem.
func TestAProgramThatFailsLeavesTheApp(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	addBook(t, srv, s, "before")
	broken := testApp("export default function Page( {\n  return <p>broken on purpose</p>;\n}\n")
	err := s.deploy(context.Background(), broken, nil)
	var problem *appProblem
	if !errors.As(err, &problem) || !strings.Contains(problem.text, "next build failed") {
		t.Fatalf("deploying a program that does not build: %v, want an appProblem with the build's output", err)
	}
	if gen := s.statusNow().Generation; gen != 2 {
		t.Fatalf("generation after a failed deployment: %d, want 2", gen)
	}
	if got := books(t, srv, s); titles(got) != "before" {
		t.Fatalf("after a failed deployment: %q, want before", titles(got))
	}
}

// A new program takes the app's data along, and the page of the old
// one, open in a browser, still gets its static files.
func TestDeployKeepsTheData(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	addBook(t, srv, s, "before")
	_, oldPage := call(t, srv, s, http.MethodGet, "/", "")
	renamed := strings.Replace(examplePage, "<h1>Reading list</h1>", "<h1>My books</h1>", 1)
	if err := s.deploy(context.Background(), testApp(renamed), []string{"call it My books"}); err != nil {
		t.Fatal(err)
	}
	if got := s.changes(); len(got) != 1 || got[0] != "call it My books" {
		t.Fatalf("changes after the deployment: %q", got)
	}
	for _, asset := range staticPaths(oldPage) {
		if code, _ := call(t, srv, s, http.MethodGet, asset, ""); code != http.StatusOK {
			t.Errorf("GET %s of the old page after the deployment: %d", asset, code)
		}
	}
	if _, page := call(t, srv, s, http.MethodGet, "/", ""); !strings.Contains(page, "My books") {
		t.Fatal("the new program does not serve the page")
	}
	if got := books(t, srv, s); titles(got) != "before" {
		t.Fatalf("after the deployment: %q, want before", titles(got))
	}
}

// A change saved while a new program builds is not lost: the program is
// built again on a fork that has it.
func TestDeployWhileTheAppChanges(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	renamed := strings.Replace(examplePage, "<h1>Reading list</h1>", "<h1>My books</h1>", 1)
	done := make(chan error, 1)
	go func() { done <- s.deploy(context.Background(), testApp(renamed), nil) }()
	// The app runs on while the fork builds (about a minute): this
	// change is saved after the fork was made, which the wait makes all
	// but certain. Made before, it would be in the fork, and the result
	// checked below the same.
	time.Sleep(5 * time.Second)
	addBook(t, srv, s, "during")
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, page := call(t, srv, s, http.MethodGet, "/", ""); !strings.Contains(page, "My books") {
		t.Fatal("the new program does not serve the page")
	}
	if got := books(t, srv, s); titles(got) != "during" {
		t.Fatalf("after the deployment: %q, want during", titles(got))
	}
}

// A fork of an app whose snapshot cannot be restored is started from
// the app's files.
func TestDeployOverAnUnreadableSnapshot(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	addBook(t, srv, s, "before")
	sleepNow(t, s)
	if err := os.WriteFile(filepath.Join(s.genDir(s.statusNow().Generation), snapshotFile), []byte("not a snapshot"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.deploy(context.Background(), testApp(examplePage), nil); err != nil {
		t.Fatalf("deploying over a snapshot that cannot be restored: %v", err)
	}
	if got := books(t, srv, s); titles(got) != "before" {
		t.Fatalf("after deploying over the files: %q, want before", titles(got))
	}
}

// An app whose server had ended when it was saved can still get a new
// program.
func TestDeployOverAServerThatEnded(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	addBook(t, srv, s, "kept")
	s.gate.Lock()
	s.mu.Lock()
	err := runScript(context.Background(), s.vm, `kill -9 "$(cat /tmp/app.pid)"; while [ ! -e /tmp/app.exit ]; do sleep 0.05; done`)
	if err == nil {
		err = s.saveLocked(context.Background(), s.vm, s.current.Load())
	}
	s.mu.Unlock()
	s.gate.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := s.deploy(context.Background(), testApp(examplePage), nil); err != nil {
		t.Fatalf("deploying over a server that ended: %v", err)
	}
	if got := books(t, srv, s); titles(got) != "kept" {
		t.Fatalf("after the deployment: %q, want kept", titles(got))
	}
}

// The apps outlive the process: a new runtime on the same directory
// serves them as they were.
func TestAppsOutliveTheProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	rt, srv := newTestRuntime(t, dir)
	s := deployed(t, rt)
	if err := s.deploy(context.Background(), testApp(examplePage), []string{"a change"}); err != nil {
		t.Fatal(err)
	}
	addBook(t, srv, s, "durable")
	srv.Close()
	rt.Close()
	// A space a crash left without its record does not keep the others
	// from serving.
	if err := os.Mkdir(filepath.Join(dir, "spaces", "damaged"), 0o755); err != nil {
		t.Fatal(err)
	}

	rt2, srv2 := newTestRuntime(t, dir)
	if _, ok := rt2.space("damaged"); ok {
		t.Error("a space without space.json was loaded")
	}
	s2, ok := rt2.space(s.id)
	if !ok {
		t.Fatalf("space %s is gone", s.id)
	}
	if got := books(t, srv2, s2); titles(got) != "durable" {
		t.Fatalf("after a restart: %q, want durable", titles(got))
	}
	if got := s2.changes(); len(got) != 1 || got[0] != "a change" {
		t.Fatalf("changes after a restart: %q, want the one deployed", got)
	}
}

func TestSpaceID(t *testing.T) {
	for _, c := range []struct {
		host string
		id   string
		ok   bool
	}{
		{"ab12cd34.localhost:8080", "ab12cd34", true},
		{"AB12CD34.localhost", "ab12cd34", true},
		{"localhost:8080", "", false},
		{"x.y.localhost:8080", "", false},
		{".localhost", "", false},
		{"example.com", "", false},
	} {
		id, ok := spaceID(c.host, "localhost")
		if id != c.id || ok != c.ok {
			t.Errorf("spaceID(%q) = %q, %v; want %q, %v", c.host, id, ok, c.id, c.ok)
		}
	}
}

func TestCodeBlock(t *testing.T) {
	for _, c := range []struct {
		reply, program string
		ok             bool
	}{
		{"Here:\n```jsx\nexport default 1;\n```\nDone.", "export default 1;\n", true},
		{"```\nexport default 2;\n```", "export default 2;\n", true},
		{"```jsx\nexport default 3;\n", "", false},
		{"no code", "", false},
	} {
		program, ok := codeBlock(c.reply)
		if program != c.program || ok != c.ok {
			t.Errorf("codeBlock(%q) = %q, %v; want %q, %v", c.reply, program, ok, c.program, c.ok)
		}
	}
}

// A page's static files come from the host: a sleeping app is not woken
// for them.
func TestStaticFilesWithoutTheMachine(t *testing.T) {
	t.Parallel()
	rt, srv := newTestRuntime(t, t.TempDir())
	s := deployed(t, rt)
	_, page := call(t, srv, s, http.MethodGet, "/", "")
	assets := staticPaths(page)
	if len(assets) == 0 {
		t.Fatal("the page names no static file")
	}
	asset := assets[0]
	sleepNow(t, s)
	code, body := call(t, srv, s, http.MethodGet, asset, "")
	if code != http.StatusOK || len(body) == 0 {
		t.Fatalf("GET %s: %d, %d bytes", asset, code, len(body))
	}
	if s.statusNow().Running {
		t.Fatalf("GET %s woke the app's machine", asset)
	}
}

// staticPaths are the paths of the static files a page names.
func staticPaths(page string) []string {
	var paths []string
	for rest := page; ; {
		start := strings.Index(rest, "/_next/static/")
		if start < 0 {
			return paths
		}
		rest = rest[start:]
		// The page names them in HTML, and in the strings of its
		// script, where a quote is escaped.
		end := strings.IndexAny(rest, `"'\`)
		if end < 0 {
			return paths
		}
		paths = append(paths, rest[:end])
		rest = rest[end:]
	}
}
