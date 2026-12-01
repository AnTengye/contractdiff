package handler

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AnTengye/contractdiff/backend/config"
	"github.com/AnTengye/contractdiff/backend/model"
	"github.com/AnTengye/contractdiff/backend/service"
	"github.com/AnTengye/contractdiff/backend/service/parser"
	"github.com/AnTengye/contractdiff/backend/service/pdfcheck"
	"github.com/gin-gonic/gin"
)

const repairTestParserType parser.ParserType = "repair-test-fixture"

var registerRepairTestParserOnce sync.Once

type repairTestParser struct {
	mu          sync.Mutex
	capturedURL string
	doneCh      chan struct{}
}

func (*repairTestParser) GetCapabilities() parser.ParserCapabilities {
	return parser.ParserCapabilities{
		Type:             repairTestParserType,
		Name:             "RepairTestFixture",
		SupportedFormats: []string{"pdf"},
		MaxFileSize:      50 << 20,
	}
}

func (*repairTestParser) CanParse(format string) bool { return strings.EqualFold(format, "pdf") }

func (p *repairTestParser) CreateTask(_ context.Context, inputURL, _ string) (string, error) {
	p.mu.Lock()
	p.capturedURL = inputURL
	ch := p.doneCh
	p.mu.Unlock()
	if ch != nil {
		close(ch)
	}
	return "", fmt.Errorf("stop after capturing canonical parser URL")
}

func (*repairTestParser) GetTaskStatus(context.Context, string) (*parser.TaskStatus, error) {
	return nil, nil
}
func (*repairTestParser) FetchResult(context.Context, string, string) (map[string]interface{}, error) {
	return nil, nil
}
func (*repairTestParser) NormalizeResult(raw map[string]interface{}) (map[string]interface{}, error) {
	return raw, nil
}

type handlerMockRepairer struct {
	available bool
	calls     atomic.Int32
	fn        func(ctx context.Context, data []byte, maxOutputBytes int64) (pdfcheck.RepairResult, error)
}

func (m *handlerMockRepairer) Available() bool { return m.available }

func (m *handlerMockRepairer) Repair(ctx context.Context, data []byte, maxOutputBytes int64) (pdfcheck.RepairResult, error) {
	m.calls.Add(1)
	return m.fn(ctx, data, maxOutputBytes)
}

func buildShiftedXref23FixturePDF() []byte {
	content := "BT /F1 12 Tf 10 50 Td (Contract) Tj ET"
	objects := make([]string, 24)
	objects[0] = "<< /Type /Catalog /Pages 2 0 R >>"
	objects[1] = "<< /Type /Pages /Kids [23 0 R] /Count 1 >>"
	objects[2] = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"
	objects[3] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content)
	for i := 4; i < 21; i++ {
		objects[i] = fmt.Sprintf("(filler-%d)", i+1)
	}
	objects[21] = "(wrong-22)"
	objects[22] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Contents 4 0 R /Resources << /Font << /F1 3 0 R >> >> >>"
	objects[23] = "(tail-24)"

	var data bytes.Buffer
	data.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	for idx, obj := range objects {
		offsets = append(offsets, data.Len())
		fmt.Fprintf(&data, "%d 0 obj\n%s\nendobj\n", idx+1, obj)
	}
	offsets[23] = offsets[22]

	xref := data.Len()
	fmt.Fprintf(&data, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, off := range offsets[1:] {
		fmt.Fprintf(&data, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&data, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xref)
	return data.Bytes()
}

func buildMultipartPDFRequest(t *testing.T, urlPath, filename string, payload []byte, parserType string) *http.Request {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("parser_type", parserType); err != nil {
		t.Fatal(err)
	}
	part, err := writer.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, urlPath, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestPDFRepairEndToEndUploadPreviewAndDedupCache(t *testing.T) {
	globalParser := &repairTestParser{}
	registerRepairTestParserOnce.Do(func() {
		if err := parser.GetRegistry().Register(globalParser); err != nil {
			t.Fatalf("failed to register test parser: %v", err)
		}
	})
	doneCh := make(chan struct{})
	globalParser.mu.Lock()
	globalParser.capturedURL = ""
	globalParser.doneCh = doneCh
	globalParser.mu.Unlock()

	var objectsMu sync.Mutex
	objects := map[string][]byte{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Query().Has("location"):
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<LocationConstraint xmlns="http://s3.amazonaws.com/doc/2006-03-01/">us-east-1</LocationConstraint>`))
		case r.Method == http.MethodPut:
			data, err := io.ReadAll(r.Body)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			if r.Header.Get("X-Amz-Content-Sha256") == "STREAMING-AWS4-HMAC-SHA256-PAYLOAD" {
				data = decodeAWSChunked(data)
			}
			objectsMu.Lock()
			objects[strings.TrimPrefix(r.URL.Path, "/pdfdiff/")] = data
			objectsMu.Unlock()
			sum := sha256.Sum256(data)
			w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:16])+`"`)
		case r.Method == http.MethodGet:
			key := strings.TrimPrefix(r.URL.Path, "/pdfdiff/")
			objectsMu.Lock()
			data, ok := objects[key]
			objectsMu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/pdf")
			_, _ = w.Write(data)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	defer server.Close()

	storage, err := service.NewMinioService(&config.MinioConfig{
		Endpoint:   strings.TrimPrefix(server.URL, "http://"),
		Bucket:     "pdfdiff",
		AccessKey:  "fixture",
		SecretKey:  "fixture-secret",
		ExpireDays: 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	rawBroken := buildShiftedXref23FixturePDF()
	canonicalFixture := docxPreviewFixturePDF()
	repairer := &handlerMockRepairer{
		available: true,
		fn: func(context.Context, []byte, int64) (pdfcheck.RepairResult, error) {
			return pdfcheck.RepairResult{Data: canonicalFixture, ExitCode: 3, Warnings: "xref rebuilt"}, nil
		},
	}

	store := service.GetContractStore()
	h := &ContractHandler{
		minioService:   storage,
		parserRegistry: parser.GetRegistry(),
		store:          store,
		timingConfig:   &config.TimingConfig{},
		pdfRepairer:    repairer,
	}

	tenant := "repair-e2e-" + fmt.Sprintf("%d", time.Now().UnixNano())
	router := gin.New()
	router.POST("/contracts/upload", func(c *gin.Context) {
		c.Set("tenant", tenant)
		c.Set("request_id", "req-repair-1")
		h.Upload(c)
	})
	router.GET("/contracts/:id/pdf", func(c *gin.Context) {
		c.Set("tenant", tenant)
		h.GetPDF(c)
	})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, buildMultipartPDFRequest(t, "/contracts/upload", "broken.pdf", rawBroken, string(repairTestParserType)))
	if w.Code != http.StatusOK {
		t.Fatalf("expected upload 200, got %d: %s", w.Code, w.Body.String())
	}

	var uploadResp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &uploadResp); err != nil {
		t.Fatal(err)
	}
	contractID, _ := uploadResp["id"].(string)
	if contractID == "" {
		t.Fatalf("missing contract id in upload response: %#v", uploadResp)
	}
	defer store.Delete(contractID)

	// Wait for async processDocument to invoke parser.CreateTask.
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for processDocument to call CreateTask")
	}
	// Give processDocument a moment to finish UpdateFailure before mutating/reading store.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c := store.Get(contractID); c != nil && c.Status == model.StatusFailed {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	globalParser.mu.Lock()
	capturedURL := globalParser.capturedURL
	globalParser.mu.Unlock()
	if !strings.Contains(capturedURL, "/canonical.pdf") {
		t.Fatalf("expected parser CreateTask to receive canonical.pdf URL, got %q", capturedURL)
	}

	stored := store.Get(contractID)
	if stored == nil {
		t.Fatal("contract not found in store")
	}
	if stored.FileHash == "" || stored.PDFHash == "" || stored.FileHash == stored.PDFHash {
		t.Fatalf("expected distinct FileHash and PDFHash, got file=%q pdf=%q", stored.FileHash, stored.PDFHash)
	}
	if !strings.HasSuffix(stored.PDFObjectKey, "/canonical.pdf") {
		t.Fatalf("expected PDFObjectKey ending with /canonical.pdf, got %q", stored.PDFObjectKey)
	}
	if !stored.Metadata.PDFRepaired || stored.Metadata.PageCount != 1 {
		t.Fatalf("unexpected contract metadata: %#v", stored.Metadata)
	}

	// Verify both original and canonical objects were stored in MinIO.
	objectsMu.Lock()
	_, hasOriginal := objects[stored.FileObjectKey]
	canonicalStoredBytes, hasCanonical := objects[stored.PDFObjectKey]
	objectsMu.Unlock()
	if !hasOriginal || !hasCanonical || !bytes.Equal(canonicalStoredBytes, canonicalFixture) {
		t.Fatalf("MinIO objects mismatch: hasOriginal=%v hasCanonical=%v", hasOriginal, hasCanonical)
	}

	// Verify GetPDF serves the repaired canonical PDF cleanly.
	previewW := httptest.NewRecorder()
	router.ServeHTTP(previewW, httptest.NewRequest(http.MethodGet, "/contracts/"+contractID+"/pdf", nil))
	if previewW.Code != http.StatusOK || !bytes.Equal(previewW.Body.Bytes(), canonicalFixture) {
		t.Fatalf("GetPDF failed: status=%d len=%d body=%s", previewW.Code, previewW.Body.Len(), previewW.Body.String())
	}

	// Mark contract completed with valid ResultSignature and upload the exact same broken raw PDF again.
	stored.Status = model.StatusCompleted
	stored.FailureStage = ""
	stored.ErrorMsg = ""
	stored.JSONData = map[string]interface{}{"paragraphs": []interface{}{}}
	store.Save(stored)

	dupW := httptest.NewRecorder()
	router.ServeHTTP(dupW, buildMultipartPDFRequest(t, "/contracts/upload", "broken.pdf", rawBroken, string(repairTestParserType)))
	if dupW.Code != http.StatusOK {
		t.Fatalf("expected duplicate upload 200, got %d: %s", dupW.Code, dupW.Body.String())
	}
	var dupResp map[string]interface{}
	if err := json.Unmarshal(dupW.Body.Bytes(), &dupResp); err != nil {
		t.Fatal(err)
	}
	if dupResp["is_duplicate"] != true || dupResp["original_id"] != contractID {
		t.Fatalf("expected duplicate cache hit for broken raw PDF, got: %#v", dupResp)
	}
	if repairer.calls.Load() != 1 {
		t.Fatalf("expected repairer to be called only once across duplicate upload, got %d", repairer.calls.Load())
	}
}

func decodeAWSChunked(raw []byte) []byte {
	var out bytes.Buffer
	rest := raw
	for len(rest) > 0 {
		lineEnd := bytes.Index(rest, []byte("\r\n"))
		if lineEnd < 0 {
			break
		}
		header := string(rest[:lineEnd])
		if semi := strings.IndexByte(header, ';'); semi >= 0 {
			header = header[:semi]
		}
		n, err := strconv.ParseInt(strings.TrimSpace(header), 16, 64)
		if err != nil || n == 0 {
			break
		}
		rest = rest[lineEnd+2:]
		if int64(len(rest)) < n {
			break
		}
		out.Write(rest[:n])
		rest = rest[n:]
		if bytes.HasPrefix(rest, []byte("\r\n")) {
			rest = rest[2:]
		}
	}
	if out.Len() == 0 {
		return raw
	}
	return out.Bytes()
}

func TestPDFUploadReturnsFriendlyChineseErrorWhenUnrepairable(t *testing.T) {
	globalParser := &repairTestParser{}
	registerRepairTestParserOnce.Do(func() {
		_ = parser.GetRegistry().Register(globalParser)
	})

	repairer := &handlerMockRepairer{
		available: true,
		fn: func(context.Context, []byte, int64) (pdfcheck.RepairResult, error) {
			return pdfcheck.RepairResult{}, fmt.Errorf("qpdf exited with code 2: damaged beyond repair")
		},
	}

	h := &ContractHandler{
		parserRegistry: parser.GetRegistry(),
		store:          service.GetContractStore(),
		pdfRepairer:    repairer,
	}

	router := gin.New()
	router.POST("/contracts/upload", func(c *gin.Context) {
		c.Set("tenant", "repair-fail-tenant")
		c.Set("request_id", "req-repair-fail")
		h.Upload(c)
	})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, buildMultipartPDFRequest(t, "/contracts/upload", "broken.pdf", buildShiftedXref23FixturePDF(), string(repairTestParserType)))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
	}

	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	errMsg := resp["error"]
	if strings.Contains(errMsg, "loading {23 0}") || strings.Contains(errMsg, "qpdf") {
		t.Fatalf("error leaked low-level details: %q", errMsg)
	}
	if !strings.Contains(errMsg, "无法自动修复") {
		t.Fatalf("expected friendly Chinese repair error message, got: %q", errMsg)
	}
}
