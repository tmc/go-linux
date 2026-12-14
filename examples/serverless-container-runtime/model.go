package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"time"
)

// modelFile is a GGUF model of Hugging Face, and the SHA-256 of its
// file.
type modelFile struct {
	file   string
	url    string
	sha256 string
}

// codingModel writes the apps: Qwen2.5-Coder-1.5B-Instruct (Apache
// License 2.0), quantized to 8 bits.
var codingModel = modelFile{
	file:   "qwen2.5-coder-1.5b-instruct-q8_0.gguf",
	url:    "https://huggingface.co/Qwen/Qwen2.5-Coder-1.5B-Instruct-GGUF/resolve/main/qwen2.5-coder-1.5b-instruct-q8_0.gguf",
	sha256: "507de59046601282ba768a9789900e6ccf60ed93ddf346730b7c68eb0715bc47",
}

// fetchModel downloads a model into dir, unless it is there already,
// and returns its path. The file is checked against its SHA-256 before
// it takes its name.
func fetchModel(ctx context.Context, dir string, m modelFile) (_ string, err error) {
	path := filepath.Join(dir, m.file)
	if sum, err := fileSHA256(path); err == nil && sum == m.sha256 {
		return path, nil
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, resp.Body.Close()) }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: %s", m.url, resp.Status)
	}
	partial := path + ".download"
	f, err := os.Create(partial)
	if err != nil {
		return "", err
	}
	log.Printf("downloading %s (%.1f GB)", m.url, float64(resp.ContentLength)/1e9)
	hash := sha256.New()
	progress := &progressWriter{total: resp.ContentLength, next: time.Now()}
	_, err = io.Copy(io.MultiWriter(f, hash, progress), resp.Body)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	if sum := hex.EncodeToString(hash.Sum(nil)); sum != m.sha256 {
		return "", fmt.Errorf("%s: the download's SHA-256 is %s, not %s", m.url, sum, m.sha256)
	}
	return path, os.Rename(partial, path)
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	if err := errors.Join(err, f.Close()); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// progressWriter logs how much of a download has come, every few
// seconds.
type progressWriter struct {
	total, done int64
	next        time.Time
}

func (p *progressWriter) Write(b []byte) (int, error) {
	p.done += int64(len(b))
	if now := time.Now(); now.After(p.next) {
		p.next = now.Add(5 * time.Second)
		log.Printf("%.0f%%", 100*float64(p.done)/float64(p.total))
	}
	return len(b), nil
}
