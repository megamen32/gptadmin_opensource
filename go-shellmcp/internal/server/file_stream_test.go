package server

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/megamen32/gptadmin/go-shellmcp/internal/fsacl"
)

func TestStreamFileRangeBeyondTransferLimit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.WriteAt([]byte("tail"), transferFileLimit); err != nil {
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{dir}
	request := httptest.NewRequest("GET", "/download", nil)
	request.Header.Set("Range", "bytes=-4")
	response := httptest.NewRecorder()
	err = serveTransferFile(response, request, &fsacl.Policy{ReadRoots: &roots}, path, info.Size(), info.ModTime().UnixNano())
	if err != nil || response.Code != 206 || response.Body.String() != "tail" || response.Header().Get("ETag") == "" {
		t.Fatalf("range: status=%d body length=%d err=%v", response.Code, response.Body.Len(), err)
	}
}

func TestStreamUploadResumeAndPublish(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "saved")
	roots := []string{dir}
	upload, err := newStreamUpload(&fsacl.Policy{WriteRoots: &roots}, path, 6, false)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.close()
	_, err = upload.receive(context.Background(), 0, 6, 6, strings.NewReader("abc"))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("short PUT: %v", err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("partial file published")
	}
	digest, err := upload.receive(context.Background(), 3, 3, 6, strings.NewReader("def"))
	if err != nil || digest != transferDigest([]byte("abcdef")) {
		t.Fatalf("resume: %s %v", digest, err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "abcdef" {
		t.Fatalf("destination: %q %v", data, err)
	}
}

func TestStreamUploadPublicationPolicy(t *testing.T) {
	dir := t.TempDir()
	roots := []string{dir}
	policy := &fsacl.Policy{WriteRoots: &roots}
	path := filepath.Join(dir, "saved")
	if escaped, err := newStreamUpload(policy, filepath.Join(t.TempDir(), "outside"), 3, false); err == nil {
		escaped.close()
		t.Fatal("opened staging file outside allowed roots")
	}
	staged, err := newStreamUpload(policy, path, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	defer staged.close()
	if _, err := staged.receive(context.Background(), 0, 4, 4, strings.NewReader("abcd")); err == nil {
		t.Fatal("oversized transfer admitted")
	}
	if err := os.WriteFile(path, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := staged.receive(context.Background(), 0, 3, 3, strings.NewReader("new")); err == nil {
		t.Fatal("overwrote concurrent destination")
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "old" {
		t.Fatalf("original file: %q %v", data, err)
	}
	replace, err := newStreamUpload(policy, path, 3, true)
	if err != nil {
		t.Fatal(err)
	}
	defer replace.close()
	if _, err := replace.receive(context.Background(), 0, 3, 3, strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != "new" {
		t.Fatalf("replacement: %q %v", data, err)
	}
}

func TestStreamUploadRejectsSourceDigestMismatch(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "saved")
	roots := []string{dir}
	upload, err := newStreamUpload(&fsacl.Policy{WriteRoots: &roots}, path, 3, false)
	if err != nil {
		t.Fatal(err)
	}
	defer upload.close()
	upload.expected = transferDigest([]byte("abc"))
	if _, err := upload.receive(context.Background(), 0, 3, 3, strings.NewReader("bad")); err == nil {
		t.Fatal("published unchecked bytes")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected destination: %v", err)
	}
}
