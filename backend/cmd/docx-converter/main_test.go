package main

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestConvertDOCXPreservesInputAndRecoversAfterTimeout(t *testing.T) {
	const pdf = "%PDF-1.7\n"
	var dirs []string
	handler := convertDOCX(100*time.Millisecond, func(ctx context.Context, dir string) error {
		dirs = append(dirs, dir)
		source, err := os.ReadFile(filepath.Join(dir, "document.docx"))
		if err != nil {
			t.Fatal(err)
		}
		switch string(source) {
		case "slow request":
			<-ctx.Done()
			return ctx.Err()
		case "next request":
			return os.WriteFile(filepath.Join(dir, "document.pdf"), []byte(pdf), 0600)
		default:
			t.Fatal("renderer did not receive the uploaded bytes")
			return nil
		}
	})

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, uploadRequest(t, "slow request"))
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("timeout response = %d, want 503", response.Code)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, uploadRequest(t, "next request"))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/pdf" || response.Body.String() != pdf {
		t.Fatalf("successful response = %d, %s, %q", response.Code, response.Header().Get("Content-Type"), response.Body)
	}
	if len(dirs) != 2 || dirs[0] == dirs[1] {
		t.Fatalf("want distinct workspaces for both requests, got %v", dirs)
	}
	for _, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("workspace was not removed: %v", err)
		}
	}
}

func TestConvertDOCXRejectsMultipleFiles(t *testing.T) {
	handler := convertDOCX(time.Second, func(context.Context, string) error {
		t.Fatal("renderer must not run for a malformed request")
		return nil
	})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, uploadRequest(t, "first", "second"))
	if response.Code != http.StatusBadRequest {
		t.Fatalf("response = %d, want 400", response.Code)
	}
}

func uploadRequest(t *testing.T, files ...string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for _, data := range files {
		part, err := form.CreateFormFile("files", "合同.docx")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write([]byte(data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "/forms/libreoffice/convert", &body)
	r.Header.Set("Content-Type", form.FormDataContentType())
	return r
}
