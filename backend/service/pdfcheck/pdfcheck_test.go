package pdfcheck

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"testing"
)

func testPDF(text string) []byte {
	content := fmt.Sprintf("BT /F1 12 Tf 10 50 Td (%s) Tj ET", text)
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	return testPDFObjects(objects)
}

func testPDFObjects(objects []string) []byte {
	var data bytes.Buffer
	data.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	for index, object := range objects {
		offsets = append(offsets, data.Len())
		fmt.Fprintf(&data, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	xrefOffset := data.Len()
	fmt.Fprintf(&data, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&data, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&data, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return data.Bytes()
}

func TestValidateChecksReadableStructureAndTextLayer(t *testing.T) {
	data := testPDF("Known Sample")
	info, err := Validate(data, Options{TextSample: "Known Sample", RequireText: true})
	if err != nil {
		t.Fatalf("valid PDF rejected: %v", err)
	}
	if info.PageCount != 1 || info.TextChars == 0 || info.SHA256 == "" {
		t.Fatalf("unexpected PDF info: %#v", info)
	}
	if info.Pages[0].Width != 200 || info.Pages[0].Height != 100 {
		t.Fatalf("unexpected page geometry: %#v", info.Pages[0])
	}
}

func TestValidateRejectsHeaderOnlyAndOversizedPDF(t *testing.T) {
	if _, err := Validate([]byte("%PDF-1.7\nnot a PDF"), Options{}); err == nil {
		t.Fatal("header-only body was accepted")
	}
	data := testPDF("sample")
	if _, err := Validate(data, Options{MaxBytes: int64(len(data) - 1)}); err == nil {
		t.Fatal("oversized PDF was accepted")
	}
}

func TestValidateReadsLegacyEncryptedObjectStream(t *testing.T) {
	// This synthetic PDF uses 40-bit RC4 with an empty user password.
	// Both the page tree and page dictionary are in an encrypted object stream.
	data, err := os.ReadFile("testdata/rc4-object-stream.pdf")
	if err != nil {
		t.Fatal(err)
	}
	info, err := Validate(data, Options{TextSample: "PDF upload compatibility fixture", RequireText: true})
	if err != nil {
		t.Fatalf("readable PDF rejected: %v", err)
	}
	if info.PageCount != 1 || info.Pages[0].Width != 320 || info.Pages[0].Height != 120 {
		t.Fatalf("unexpected page geometry: %#v", info.Pages)
	}
}

func TestValidateRejectsMissingTextSample(t *testing.T) {
	if _, err := Validate(testPDF("actual text"), Options{TextSample: "missing", RequireText: true}); err == nil {
		t.Fatal("PDF without the known text sample was accepted")
	}
}

func TestValidateRejectsWhitespaceOnlyTextLayer(t *testing.T) {
	if _, err := Validate(testPDF("   "), Options{RequireText: true}); err == nil {
		t.Fatal("PDF with only whitespace was accepted as readable text")
	}
}

func TestValidateDecodesIdentityHTextUsingToUnicode(t *testing.T) {
	content := "BT /F1 12 Tf 10 50 Td <00010002000300040005> Tj ET"
	cmap := `/CIDInit /ProcSet findresource begin
12 dict begin
begincmap
/CIDSystemInfo << /Registry (Adobe) /Ordering (UCS) /Supplement 0 >> def
/CMapName /Adobe-Identity-UCS def
/CMapType 2 def
1 begincodespacerange
<0000> <FFFF>
endcodespacerange
5 beginbfchar
<0001> <5408>
<0002> <540C>
<0003> <5DF2>
<0004> <786E>
<0005> <8BA4>
endbfchar
endcmap
CMapName currentdict /CMap defineresource pop
end end`
	data := testPDFObjects([]string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content),
		"<< /Type /Font /Subtype /Type0 /BaseFont /NotoSansCJK /Encoding /Identity-H /DescendantFonts [6 0 R] /ToUnicode 7 0 R >>",
		"<< /Type /Font /Subtype /CIDFontType2 /BaseFont /NotoSansCJK /CIDSystemInfo << /Registry (Adobe) /Ordering (Identity) /Supplement 0 >> /DW 1000 >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(cmap), cmap),
	})
	info, err := Validate(data, Options{TextSample: "合同已确认", RequireText: true})
	if err != nil {
		t.Fatalf("valid Chinese text rejected: %v", err)
	}
	if info.Text != "合同已确认" {
		t.Fatalf("unexpected decoded text: %q", info.Text)
	}
	if _, err := Validate(data, Options{TextSample: "合同未确认", RequireText: true}); err == nil {
		t.Fatal("Chinese PDF with a different source text sample was accepted")
	}
}

func testPDFWithCorruptedContentStream() []byte {
	// Valid page geometry and catalog, but content stream references an unknown FlateDecode filter
	// or malformed zlib data so page.GetPlainText fails while geometry remains readable.
	objects := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 210 297] /Contents 4 0 R >>",
		"<< /Length 12 /Filter /FlateDecode >>\nstream\nnot-zlib-raw\nendstream",
	}
	return testPDFObjects(objects)
}

func testPDFWithShiftedXref23() []byte {
	// Objects 1..21 are harmless dummy strings; object 22 is a valid Page; object 23 is Catalog
	// pointing to Pages, OR Pages points to 23 0 R while xref entry 23 mistakenly points to object 22's offset.
	content := "BT /F1 12 Tf 10 50 Td (Hello) Tj ET"
	objects := make([]string, 25)
	objects[0] = "<< /Type /Catalog /Pages 2 0 R >>"                                                                        // 1
	objects[1] = "<< /Type /Pages /Kids [23 0 R] /Count 1 >>"                                                               // 2 -> references 23 0 R
	objects[2] = "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>"                                                   // 3
	objects[3] = fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(content), content)                              // 4
	for i := 4; i < 21; i++ {                                                                                               // 5..21
		objects[i] = fmt.Sprintf("(filler-%d)", i+1)
	}
	objects[21] = "(wrong-target-22)"                                                                                       // 22
	objects[22] = "<< /Type /Page /Parent 2 0 R /MediaBox [0 0 200 100] /Contents 4 0 R /Resources << /Font << /F1 3 0 R >> >> >>" // 23
	objects[23] = "(tail-24)"                                                                                               // 24
	objects[24] = "(tail-25)"                                                                                               // 25

	var data bytes.Buffer
	data.WriteString("%PDF-1.4\n")
	offsets := []int{0}
	for index, object := range objects {
		offsets = append(offsets, data.Len())
		fmt.Fprintf(&data, "%d 0 obj\n%s\nendobj\n", index+1, object)
	}
	// Introduce the exact xref shift: entry 23 points to object 22's offset.
	offsets[23] = offsets[22]

	xrefOffset := data.Len()
	fmt.Fprintf(&data, "xref\n0 %d\n0000000000 65535 f \n", len(objects)+1)
	for _, offset := range offsets[1:] {
		fmt.Fprintf(&data, "%010d 00000 n \n", offset)
	}
	fmt.Fprintf(&data, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objects)+1, xrefOffset)
	return data.Bytes()
}

func TestValidateSkipsPlainTextUnlessRequested(t *testing.T) {
	data := testPDFWithCorruptedContentStream()
	info, err := Validate(data, Options{})
	if err != nil {
		t.Fatalf("geometry-only validation should skip content stream text extraction, got error: %v", err)
	}
	if info.PageCount != 1 || len(info.Pages) != 1 || info.Pages[0].Width != 210 || info.Pages[0].Height != 297 {
		t.Fatalf("unexpected page info: %#v", info)
	}
	if _, err := Validate(data, Options{RequireText: true}); err == nil {
		t.Fatal("RequireText=true should fail when content stream cannot be decoded")
	}
}

func TestValidateReproducesShiftedXref23AndClassifiesErrors(t *testing.T) {
	shifted := testPDFWithShiftedXref23()
	_, err := Validate(shifted, Options{})
	if err == nil {
		t.Fatal("expected shifted xref PDF to fail direct Validate")
	}
	if !strings.Contains(err.Error(), "loading {23 0}: found {22 0}") {
		t.Fatalf("expected error to contain 'loading {23 0}: found {22 0}', got: %v", err)
	}
	if FailureCode(err) != CodeUnreadable {
		t.Fatalf("expected FailureCode=%q, got %q", CodeUnreadable, FailureCode(err))
	}
	if strings.Contains(UserMessage(err), "loading {23 0}") {
		t.Fatalf("UserMessage leaked low-level parser internals: %q", UserMessage(err))
	}

	cases := []struct {
		name     string
		data     []byte
		opts     Options
		wantCode string
	}{
		{name: "empty", data: nil, wantCode: CodeEmpty},
		{name: "too_large", data: testPDF("x"), opts: Options{MaxBytes: 4}, wantCode: CodeTooLarge},
		{name: "html", data: []byte("<html>not a pdf</html>"), wantCode: CodeNotPDF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Validate(tc.data, tc.opts)
			if err == nil {
				t.Fatal("expected error")
			}
			if FailureCode(err) != tc.wantCode {
				t.Fatalf("want code %q, got %q (err=%v)", tc.wantCode, FailureCode(err), err)
			}
			if UserMessage(err) == "" {
				t.Fatal("UserMessage should not be empty")
			}
		})
	}
}

func TestValidateAcceptsPDF20Header(t *testing.T) {
	pdf20 := bytes.Replace(testPDF("PDF20"), []byte("%PDF-1.4"), []byte("%PDF-2.0"), 1)
	if !looksLikePDF(pdf20) {
		t.Fatal("looksLikePDF should recognize %PDF-2.0")
	}
	// ledongthuc/pdf itself rejects >1.7, which PrepareCanonical repairs; Validate should fail at structure stage, not envelope/not_pdf.
	_, err := Validate(pdf20, Options{})
	if err == nil {
		t.Skip("upstream pdf library now supports %PDF-2.0 directly")
	}
	if FailureCode(err) != CodeUnreadable || FailureStage(err) != "structure" {
		t.Fatalf("expected structure/unreadable for PDF 2.0, got stage=%q code=%q err=%v", FailureStage(err), FailureCode(err), err)
	}
}
