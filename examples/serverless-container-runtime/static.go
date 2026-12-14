package main

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"time"

	linux "github.com/goccy/go-linux"
)

// staticFiles are the files of an app's build that never change, its
// /_next/static: the JavaScript and CSS its page loads. The runtime
// serves them from the host, as a CDN would, so that a page's assets
// neither wake the app's machine nor wait for it.
//
// Only the current build's are served. An app's page is a server
// component, so its files are Next.js's own, named by their contents:
// the same from one build to the next, and a page open across a
// deployment still finds them (TestDeployKeepsTheData).
type staticFiles struct {
	archive []byte            // the tar archive of /app/.next/static, as each generation keeps it
	files   map[string][]byte // its files by URL path: /_next/static/...
}

// staticDir is the build's static files in the machine.
const staticDir = "/app/.next/static"

// readStatic reads the static files of the build in the machine.
func readStatic(ctx context.Context, vm *linux.Machine) (*staticFiles, error) {
	var archive bytes.Buffer
	if err := vm.CopyFrom(ctx, staticDir, &archive); err != nil {
		return nil, err
	}
	return parseStatic(archive.Bytes())
}

// parseStatic reads the archive of a build's static directory, whose
// entries are named static/...
func parseStatic(archive []byte) (*staticFiles, error) {
	files := map[string][]byte{}
	tr := tar.NewReader(bytes.NewReader(archive))
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if header.Typeflag != tar.TypeReg {
			continue
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		files["/_next/"+path.Clean(header.Name)] = data
	}
	return &staticFiles{archive: archive, files: files}, nil
}

// serve answers a request for one of the files, and reports whether it
// did: false leaves the request to the app.
func (st *staticFiles) serve(w http.ResponseWriter, r *http.Request) bool {
	if st == nil || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
		return false
	}
	data, ok := st.files[r.URL.Path]
	if !ok {
		return false
	}
	if kind := mime.TypeByExtension(path.Ext(r.URL.Path)); kind != "" {
		w.Header().Set("Content-Type", kind)
	}
	// A build names its files by their content: a name is never reused
	// for other content.
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	return true
}
