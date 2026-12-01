package pdfcheck

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const (
	defaultRepairTimeout     = 20 * time.Second
	defaultRepairConcurrency = 4
	maxRepairStderrBytes     = 512
)

var (
	// ErrPasswordRequired indicates the PDF requires a user password to open.
	ErrPasswordRequired = errors.New("PDF requires an open password")
	// ErrRepairUnavailable indicates no PDF repair binary is available.
	ErrRepairUnavailable = errors.New("PDF repair tool is unavailable")
)

// RepairResult contains the normalized PDF bytes produced by a Repairer.
type RepairResult struct {
	Data       []byte
	ExitCode   int
	Warnings   string
	DurationMs int64
}

// Repairer repairs or normalizes malformed PDFs into a canonical PDF stream.
type Repairer interface {
	Available() bool
	Repair(ctx context.Context, data []byte, maxOutputBytes int64) (RepairResult, error)
}

// CanonicalResult represents the validated PDF ready for downstream parsing and preview.
type CanonicalResult struct {
	Data     []byte
	Info     Info
	Repaired bool
	RepairMs int64
	ExitCode int
	Warnings string
}

// QPDFRepairer normalizes malformed PDFs using the external qpdf CLI.
type QPDFRepairer struct {
	resolvedPath string
	timeout      time.Duration
	slots        chan struct{}
}

// NewQPDFRepairer constructs a QPDFRepairer. When binary is empty, it checks
// PDF_QPDF_PATH before falling back to "qpdf" on PATH.
func NewQPDFRepairer(binary string, timeout time.Duration, maxConcurrency int) *QPDFRepairer {
	if strings.TrimSpace(binary) == "" {
		binary = strings.TrimSpace(os.Getenv("PDF_QPDF_PATH"))
	}
	if binary == "" {
		binary = "qpdf"
	}
	resolved, err := exec.LookPath(binary)
	if err != nil {
		resolved = ""
	}
	if timeout <= 0 {
		timeout = defaultRepairTimeout
	}
	if maxConcurrency <= 0 {
		maxConcurrency = defaultRepairConcurrency
	}
	return &QPDFRepairer{
		resolvedPath: resolved,
		timeout:      timeout,
		slots:        make(chan struct{}, maxConcurrency),
	}
}

// Available reports whether the underlying qpdf binary was located.
func (r *QPDFRepairer) Available() bool {
	return r != nil && r.resolvedPath != ""
}

// BinaryPath returns the resolved qpdf executable path, or empty if unavailable.
func (r *QPDFRepairer) BinaryPath() string {
	if r == nil {
		return ""
	}
	return r.resolvedPath
}

// Repair rewrites data into a structurally valid, unencrypted PDF <= 1.7.
func (r *QPDFRepairer) Repair(ctx context.Context, data []byte, maxOutputBytes int64) (RepairResult, error) {
	if !r.Available() {
		return RepairResult{}, ErrRepairUnavailable
	}
	if ctx == nil {
		ctx = context.Background()
	}

	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return RepairResult{}, ctx.Err()
	}

	tmpDir, err := os.MkdirTemp("", "contractdiff-pdf-repair-*")
	if err != nil {
		return RepairResult{}, fmt.Errorf("create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	inPath := filepath.Join(tmpDir, "in.pdf")
	outPath := filepath.Join(tmpDir, "out.pdf")
	if err := os.WriteFile(inPath, data, 0o600); err != nil {
		return RepairResult{}, fmt.Errorf("write temp input PDF: %w", err)
	}

	runCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(
		runCtx,
		r.resolvedPath,
		"--decrypt",
		"--object-streams=disable",
		"--force-version=1.7",
		"--",
		inPath,
		outPath,
	)
	var stderr boundedBuffer
	stderr.limit = maxRepairStderrBytes * 4
	cmd.Stderr = &stderr

	runErr := cmd.Run()
	durationMs := time.Since(start).Milliseconds()

	exitCode := 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			return RepairResult{}, fmt.Errorf("run qpdf: %w", runErr)
		}
	}

	warnings := truncateText(stderr.String(), maxRepairStderrBytes)
	// qpdf exits with 3 when warnings were emitted (for example xref recovery)
	// but the output file was still successfully written.
	if exitCode != 0 && exitCode != 3 {
		if strings.Contains(strings.ToLower(stderr.String()), "invalid password") {
			return RepairResult{}, ErrPasswordRequired
		}
		if warnings != "" {
			return RepairResult{}, fmt.Errorf("qpdf exited with code %d: %s", exitCode, warnings)
		}
		return RepairResult{}, fmt.Errorf("qpdf exited with code %d", exitCode)
	}

	stat, err := os.Stat(outPath)
	if err != nil {
		return RepairResult{}, fmt.Errorf("stat repaired PDF: %w", err)
	}
	if stat.Size() <= 0 {
		return RepairResult{}, fmt.Errorf("repaired PDF output is empty")
	}
	if maxOutputBytes > 0 && stat.Size() > maxOutputBytes {
		return RepairResult{}, fmt.Errorf("repaired PDF exceeds maximum size of %d bytes", maxOutputBytes)
	}

	repairedBytes, err := os.ReadFile(outPath)
	if err != nil {
		return RepairResult{}, fmt.Errorf("read repaired PDF: %w", err)
	}
	return RepairResult{
		Data:       repairedBytes,
		ExitCode:   exitCode,
		Warnings:   warnings,
		DurationMs: durationMs,
	}, nil
}

// PrepareCanonical validates data via the fast path and falls back to repairer
// when the input looks like a PDF whose structure cannot be read directly.
func PrepareCanonical(ctx context.Context, data []byte, options Options, repairer Repairer) (CanonicalResult, error) {
	if len(data) == 0 {
		return CanonicalResult{}, validationError{
			error: fmt.Errorf("PDF is empty"),
			stage: "envelope",
			code:  CodeEmpty,
		}
	}
	maxBytes := options.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if int64(len(data)) > maxBytes {
		return CanonicalResult{}, validationError{
			error: fmt.Errorf("PDF exceeds maximum size of %d bytes", maxBytes),
			stage: "envelope",
			code:  CodeTooLarge,
		}
	}

	info, err := Validate(data, options)
	if err == nil {
		return CanonicalResult{
			Data:     data,
			Info:     info,
			Repaired: false,
		}, nil
	}

	if FailureCode(err) == CodePasswordRequired {
		return CanonicalResult{}, err
	}
	if !looksLikePDF(data) {
		return CanonicalResult{}, validationError{
			error: fmt.Errorf("invalid PDF header"),
			stage: "envelope",
			code:  CodeNotPDF,
		}
	}
	if repairer == nil || !repairer.Available() {
		return CanonicalResult{}, err
	}

	repaired, repairErr := repairer.Repair(ctx, data, maxBytes)
	if repairErr != nil {
		if errors.Is(repairErr, ErrPasswordRequired) {
			return CanonicalResult{}, validationError{
				error: repairErr,
				stage: "repair",
				code:  CodePasswordRequired,
			}
		}
		return CanonicalResult{}, validationError{
			error: fmt.Errorf("PDF repair failed: %w", repairErr),
			stage: "repair",
			code:  CodeRepairFailed,
		}
	}

	repairedInfo, valErr := Validate(repaired.Data, options)
	if valErr != nil {
		return CanonicalResult{}, validationError{
			error: fmt.Errorf("repaired PDF is still unreadable: %w", valErr),
			stage: "repair_validate",
			code:  CodeRepairFailed,
		}
	}

	return CanonicalResult{
		Data:     repaired.Data,
		Info:     repairedInfo,
		Repaired: true,
		RepairMs: repaired.DurationMs,
		ExitCode: repaired.ExitCode,
		Warnings: repaired.Warnings,
	}, nil
}

type boundedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	if b.limit <= 0 || b.buf.Len() >= b.limit {
		return len(p), nil
	}
	remain := b.limit - b.buf.Len()
	if len(p) > remain {
		_, _ = b.buf.Write(p[:remain])
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *boundedBuffer) String() string {
	return b.buf.String()
}

func truncateText(value string, max int) string {
	trimmed := strings.TrimSpace(value)
	if max <= 0 || len(trimmed) <= max {
		return trimmed
	}
	return strings.TrimSpace(trimmed[:max]) + "..."
}
