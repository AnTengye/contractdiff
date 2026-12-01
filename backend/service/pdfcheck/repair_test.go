package pdfcheck

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type mockRepairer struct {
	available bool
	calls     atomic.Int32
	fn        func(ctx context.Context, data []byte, maxOutputBytes int64) (RepairResult, error)
}

func (m *mockRepairer) Available() bool { return m.available }

func (m *mockRepairer) Repair(ctx context.Context, data []byte, maxOutputBytes int64) (RepairResult, error) {
	m.calls.Add(1)
	return m.fn(ctx, data, maxOutputBytes)
}

func TestPrepareCanonicalFastPathSkipsRepairer(t *testing.T) {
	repairer := &mockRepairer{
		available: true,
		fn: func(context.Context, []byte, int64) (RepairResult, error) {
			t.Fatal("repairer should not be called for a valid PDF")
			return RepairResult{}, nil
		},
	}

	valid := testPDF("Valid Contract")
	res, err := PrepareCanonical(context.Background(), valid, Options{}, repairer)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.Repaired || !bytes.Equal(res.Data, valid) {
		t.Fatalf("expected unrepaired fast-path result")
	}
	if repairer.calls.Load() != 0 {
		t.Fatalf("expected 0 repair calls, got %d", repairer.calls.Load())
	}
}

func TestPrepareCanonicalRepairsShiftedXrefPDF(t *testing.T) {
	repairedFixture := testPDF("Repaired Contract")
	repairer := &mockRepairer{
		available: true,
		fn: func(_ context.Context, _ []byte, _ int64) (RepairResult, error) {
			return RepairResult{
				Data:       repairedFixture,
				ExitCode:   3,
				Warnings:   "WARNING: xref rebuilt",
				DurationMs: 12,
			}, nil
		},
	}

	shifted := testPDFWithShiftedXref23()
	res, err := PrepareCanonical(context.Background(), shifted, Options{}, repairer)
	if err != nil {
		t.Fatalf("expected repair to succeed, got: %v", err)
	}
	if !res.Repaired || res.ExitCode != 3 || res.Info.PageCount != 1 {
		t.Fatalf("unexpected canonical result: %#v", res)
	}
	if !bytes.Equal(res.Data, repairedFixture) {
		t.Fatal("canonical bytes did not match repaired fixture")
	}
	if repairer.calls.Load() != 1 {
		t.Fatalf("expected 1 repair call, got %d", repairer.calls.Load())
	}
}

func TestPrepareCanonicalRejectsDisguisedFilesWithoutCallingRepairer(t *testing.T) {
	repairer := &mockRepairer{
		available: true,
		fn: func(context.Context, []byte, int64) (RepairResult, error) {
			t.Fatal("repairer must never be invoked for disguised non-PDF files")
			return RepairResult{}, nil
		},
	}

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{name: "html", data: []byte("<!DOCTYPE html><html>%PDF-1.4</html>")},
		{name: "xml", data: []byte("<?xml version=\"1.0\"?><error>%PDF-1.7</error>")},
		{name: "zip_docx", data: []byte("PK\x03\x04%PDF-1.4")},
		{name: "json", data: []byte(`{"error":"%PDF-1.7"}`)},
		{name: "plain", data: []byte("plain text without pdf header")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := PrepareCanonical(context.Background(), tc.data, Options{}, repairer)
			if err == nil {
				t.Fatal("expected disguised file to be rejected")
			}
			if FailureCode(err) != CodeNotPDF {
				t.Fatalf("expected code %q, got %q (err=%v)", CodeNotPDF, FailureCode(err), err)
			}
			if repairer.calls.Load() != 0 {
				t.Fatalf("repairer should not be called for %s", tc.name)
			}
		})
	}
}

func TestPrepareCanonicalHandlesErrorBranchesAndDegradation(t *testing.T) {
	shifted := testPDFWithShiftedXref23()

	t.Run("password_required_from_repairer", func(t *testing.T) {
		repairer := &mockRepairer{
			available: true,
			fn: func(context.Context, []byte, int64) (RepairResult, error) {
				return RepairResult{}, ErrPasswordRequired
			},
		}
		_, err := PrepareCanonical(context.Background(), shifted, Options{}, repairer)
		if FailureCode(err) != CodePasswordRequired {
			t.Fatalf("expected %q, got %q (%v)", CodePasswordRequired, FailureCode(err), err)
		}
	})

	t.Run("repairer_returns_still_broken_pdf", func(t *testing.T) {
		repairer := &mockRepairer{
			available: true,
			fn: func(context.Context, []byte, int64) (RepairResult, error) {
				return RepairResult{Data: []byte("%PDF-1.4\nbroken")}, nil
			},
		}
		_, err := PrepareCanonical(context.Background(), shifted, Options{}, repairer)
		if FailureCode(err) != CodeRepairFailed || FailureStage(err) != "repair_validate" {
			t.Fatalf("expected repair_validate/%q, got %s/%s (%v)", CodeRepairFailed, FailureStage(err), FailureCode(err), err)
		}
	})

	t.Run("repairer_unavailable_degrades_gracefully", func(t *testing.T) {
		repairer := &mockRepairer{available: false}
		_, err := PrepareCanonical(context.Background(), shifted, Options{}, repairer)
		if FailureCode(err) != CodeUnreadable || !strings.Contains(err.Error(), "loading {23 0}: found {22 0}") {
			t.Fatalf("expected original unreadable error, got: %v", err)
		}
	})
}

func writeFakeQPDFScript(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture requires POSIX shell")
	}
	dir := t.TempDir()
	scriptPath := filepath.Join(dir, "fake-qpdf.sh")
	content := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(scriptPath, []byte(content), 0o700); err != nil {
		t.Fatal(err)
	}
	return scriptPath
}

func TestQPDFRepairerExitCodesLimitsAndTimeout(t *testing.T) {
	sampleOut := testPDF("Normalized")

	t.Run("exit_0_success", func(t *testing.T) {
		outFixture := filepath.Join(t.TempDir(), "fixture.pdf")
		if err := os.WriteFile(outFixture, sampleOut, 0o600); err != nil {
			t.Fatal(err)
		}
		script := writeFakeQPDFScript(t, `
out=""
for arg in "$@"; do out="$arg"; done
cp "`+outFixture+`" "$out"
exit 0
`)
		r := NewQPDFRepairer(script, 5*time.Second, 2)
		res, err := r.Repair(context.Background(), []byte("in"), 1<<20)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.ExitCode != 0 || !bytes.Equal(res.Data, sampleOut) {
			t.Fatalf("unexpected result: exit=%d len=%d", res.ExitCode, len(res.Data))
		}
	})

	t.Run("exit_3_with_warnings_is_accepted", func(t *testing.T) {
		outFixture := filepath.Join(t.TempDir(), "fixture.pdf")
		if err := os.WriteFile(outFixture, sampleOut, 0o600); err != nil {
			t.Fatal(err)
		}
		script := writeFakeQPDFScript(t, `
out=""
for arg in "$@"; do out="$arg"; done
cp "`+outFixture+`" "$out"
echo "WARNING: file had damaged xref table" >&2
exit 3
`)
		r := NewQPDFRepairer(script, 5*time.Second, 2)
		res, err := r.Repair(context.Background(), []byte("in"), 1<<20)
		if err != nil {
			t.Fatalf("exit code 3 should succeed, got: %v", err)
		}
		if res.ExitCode != 3 || !strings.Contains(res.Warnings, "damaged xref") {
			t.Fatalf("unexpected exit=3 result: %#v", res)
		}
	})

	t.Run("exit_2_invalid_password", func(t *testing.T) {
		script := writeFakeQPDFScript(t, `
echo "qpdf: in.pdf: invalid password" >&2
exit 2
`)
		r := NewQPDFRepairer(script, 5*time.Second, 2)
		_, err := r.Repair(context.Background(), []byte("in"), 1<<20)
		if !errors.Is(err, ErrPasswordRequired) {
			t.Fatalf("expected ErrPasswordRequired, got: %v", err)
		}
	})

	t.Run("output_exceeds_max_bytes", func(t *testing.T) {
		outFixture := filepath.Join(t.TempDir(), "fixture.pdf")
		if err := os.WriteFile(outFixture, sampleOut, 0o600); err != nil {
			t.Fatal(err)
		}
		script := writeFakeQPDFScript(t, `
out=""
for arg in "$@"; do out="$arg"; done
cp "`+outFixture+`" "$out"
exit 0
`)
		r := NewQPDFRepairer(script, 5*time.Second, 2)
		_, err := r.Repair(context.Background(), []byte("in"), 16)
		if err == nil || !strings.Contains(err.Error(), "exceeds maximum size") {
			t.Fatalf("expected size limit error, got: %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		script := writeFakeQPDFScript(t, `
sleep 2
exit 0
`)
		r := NewQPDFRepairer(script, 100*time.Millisecond, 1)
		_, err := r.Repair(context.Background(), []byte("in"), 1<<20)
		if err == nil {
			t.Fatal("expected timeout error")
		}
	})
}

func TestQPDFRepairerRealIntegration(t *testing.T) {
	if _, err := exec.LookPath("qpdf"); err != nil {
		t.Skip("qpdf binary is not installed in local environment")
	}

	repairer := NewQPDFRepairer("", 10*time.Second, 2)
	if !repairer.Available() {
		t.Fatal("expected QPDFRepairer to be available when qpdf is on PATH")
	}

	t.Run("shifted_xref_23", func(t *testing.T) {
		res, err := PrepareCanonical(context.Background(), testPDFWithShiftedXref23(), Options{}, repairer)
		if err != nil {
			t.Fatalf("real qpdf failed to repair shifted xref PDF: %v", err)
		}
		if !res.Repaired || res.Info.PageCount != 1 || res.Info.Pages[0].Width != 200 || res.Info.Pages[0].Height != 100 {
			t.Fatalf("unexpected repaired info: %#v", res.Info)
		}
	})

	t.Run("pdf_2_0", func(t *testing.T) {
		pdf20 := bytes.Replace(testPDF("PDF20"), []byte("%PDF-1.4"), []byte("%PDF-2.0"), 1)
		res, err := PrepareCanonical(context.Background(), pdf20, Options{}, repairer)
		if err != nil {
			t.Fatalf("real qpdf failed to normalize PDF 2.0: %v", err)
		}
		if !res.Repaired || !bytes.HasPrefix(res.Data, []byte("%PDF-1.")) || res.Info.PageCount != 1 {
			t.Fatalf("unexpected PDF 2.0 normalization result: repaired=%v pages=%d", res.Repaired, res.Info.PageCount)
		}
	})
}
