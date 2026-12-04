package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

const (
	maxDocumentBytes  = 50 << 20
	maxMultipartBytes = maxDocumentBytes + (1 << 20)
	conversionTimeout = 75 * time.Second
	socketPath        = "/run/contractdiff-docx/converter.sock"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "healthcheck" {
		client := http.Client{
			Timeout: 2 * time.Second,
			Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
			}},
		}
		resp, err := client.Get("http://localhost/health")
		if err != nil {
			os.Exit(1)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			os.Exit(1)
		}
		return
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("POST /forms/libreoffice/convert", convertDOCX(conversionTimeout, runLibreOffice))
	server := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      85 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		slog.Error("listen on DOCX socket", "error", err)
		os.Exit(1)
	}
	if err := os.Chmod(socketPath, 0660); err != nil {
		listener.Close()
		slog.Error("set DOCX socket permissions", "error", err)
		os.Exit(1)
	}
	slog.Error("DOCX converter stopped", "error", server.Serve(listener))
	os.Exit(1)
}

func convertDOCX(timeout time.Duration, render func(context.Context, string) error) http.HandlerFunc {
	// Serialize LibreOffice work to bound CPU and memory use.
	slot := make(chan struct{}, 1)
	return func(w http.ResponseWriter, r *http.Request) {
		started := time.Now()
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()

		dir, err := os.MkdirTemp("", "docx-")
		if err != nil {
			slog.Error("create DOCX workspace", "error", err)
			http.Error(w, "conversion workspace unavailable", http.StatusServiceUnavailable)
			return
		}
		defer os.RemoveAll(dir)
		if status, err := saveDOCX(w, r, filepath.Join(dir, "document.docx")); err != nil {
			http.Error(w, err.Error(), status)
			return
		}

		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			http.Error(w, "DOCX conversion timed out in queue", http.StatusServiceUnavailable)
			return
		}
		if err := render(ctx, dir); err != nil {
			slog.Warn("DOCX conversion failed", "error", err, "elapsed_ms", time.Since(started).Milliseconds())
			if ctx.Err() != nil {
				http.Error(w, "DOCX conversion timed out", http.StatusServiceUnavailable)
				return
			}
			http.Error(w, "LibreOffice could not convert the DOCX", http.StatusUnprocessableEntity)
			return
		}
		pdf, size, err := openPDF(filepath.Join(dir, "document.pdf"))
		if err != nil {
			slog.Warn("DOCX conversion output rejected", "error", err)
			http.Error(w, "LibreOffice did not return a usable PDF", http.StatusUnprocessableEntity)
			return
		}
		defer pdf.Close()
		w.Header().Set("Content-Type", "application/pdf")
		w.Header().Set("Content-Length", strconv.FormatInt(size, 10))
		if _, err := io.CopyN(w, pdf, size); err != nil {
			slog.Warn("send converted PDF", "error", err)
			return
		}
		slog.Info("DOCX converted", "elapsed_ms", time.Since(started).Milliseconds(), "pdf_bytes", size)
	}
}

func saveDOCX(w http.ResponseWriter, r *http.Request, path string) (int, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxMultipartBytes)
	reader, err := r.MultipartReader()
	if err != nil {
		return http.StatusBadRequest, errors.New("expected a multipart DOCX upload")
	}
	part, err := reader.NextPart()
	if err != nil || part.FormName() != "files" || part.FileName() == "" {
		return http.StatusBadRequest, errors.New("expected one DOCX in the files field")
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		slog.Error("create temporary DOCX", "error", err)
		return http.StatusServiceUnavailable, errors.New("conversion workspace unavailable")
	}
	size, copyErr := io.Copy(file, io.LimitReader(part, maxDocumentBytes+1))
	closeErr := file.Close()
	var maxErr *http.MaxBytesError
	if size > maxDocumentBytes || errors.As(copyErr, &maxErr) {
		return http.StatusRequestEntityTooLarge, errors.New("DOCX exceeds 50 MiB")
	}
	if copyErr != nil || closeErr != nil || size == 0 {
		return http.StatusBadRequest, errors.New("could not read DOCX upload")
	}
	if _, err := reader.NextPart(); !errors.Is(err, io.EOF) {
		return http.StatusBadRequest, errors.New("expected one DOCX in the files field")
	}
	return 0, nil
}

func runLibreOffice(ctx context.Context, dir string) error {
	profile := url.URL{Scheme: "file", Path: filepath.Join(dir, "profile")}
	cmd := exec.CommandContext(ctx, "/usr/bin/libreoffice", "-env:UserInstallation="+profile.String(),
		"--headless", "--norestore", "--convert-to", "pdf:writer_pdf_Export", "--outdir", dir,
		filepath.Join(dir, "document.docx"))
	cmd.Env = append(os.Environ(), "HOME="+dir, "TMPDIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// LibreOffice launches a child process which can outlive its wrapper.
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	return cmd.Run()
}

func openPDF(path string) (*os.File, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, 0, err
	}
	if info.Size() > maxDocumentBytes {
		file.Close()
		return nil, 0, errors.New("PDF exceeds 50 MiB")
	}
	var header [5]byte
	if _, err := file.ReadAt(header[:], 0); err != nil || string(header[:]) != "%PDF-" {
		file.Close()
		return nil, 0, errors.New("output is not a PDF")
	}
	return file, info.Size(), nil
}
