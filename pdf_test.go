package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestConvertJPEGAndPNGInArgumentOrder(t *testing.T) {
	dir := t.TempDir()
	jpegPath := filepath.Join(dir, "first.jpg")
	pngPath := filepath.Join(dir, "second.png")
	writeJPEG(t, jpegPath, color.RGBA{R: 220, G: 20, B: 30, A: 255})
	writePNGSize(t, pngPath, color.NRGBA{R: 10, G: 80, B: 180, A: 120}, 3, 2)
	output := filepath.Join(dir, "result.pdf")

	err := convertImages([]string{jpegPath, pngPath}, output, convertOptions{
		maxPixels: 100,
		dpi:       300,
	})
	if err != nil {
		t.Fatal(err)
	}
	data := readFile(t, output)
	assertPDF(t, data, 2)

	firstAt := bytes.Index(data, []byte("/MediaBox [0 0 0.480000 0.480000]"))
	secondAt := bytes.Index(data, []byte("/MediaBox [0 0 0.720000 0.480000]"))
	if firstAt < 0 || secondAt < 0 || firstAt >= secondAt {
		t.Fatalf("embedded image order does not match argument order: first=%d second=%d", firstAt, secondAt)
	}
	if !bytes.Contains(data, []byte("/SMask")) {
		t.Fatal("PNG alpha soft mask is missing")
	}
	if !bytes.Contains(data, []byte("/BitsPerComponent 8")) {
		t.Fatal("8-bit PNG samples are not represented in the PDF")
	}
	if pdfinfo, err := exec.LookPath("pdfinfo"); err == nil {
		result, err := exec.Command(pdfinfo, output).CombinedOutput()
		if err != nil {
			t.Fatalf("pdfinfo rejected generated PDF: %v\n%s", err, result)
		}
		if !bytes.Contains(result, []byte("Pages:           2")) {
			t.Fatalf("pdfinfo reported unexpected page count:\n%s", result)
		}
	}
}

func Test16BitPNGPrecisionIsPreserved(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "sixteen-bit.png")
	output := filepath.Join(dir, "sixteen-bit.pdf")
	write16BitPNG(t, input)
	if err := convertImages([]string{input}, output, convertOptions{maxPixels: 100, dpi: 300}); err != nil {
		t.Fatal(err)
	}
	data := readFile(t, output)
	if !bytes.Contains(data, []byte("/BitsPerComponent 16")) {
		t.Fatal("16-bit PNG samples were reduced to 8 bits")
	}
}

func TestImagePixelLimitIsCheckedBeforeDecode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "large.png")
	writePNG(t, path, color.NRGBA{R: 1, G: 2, B: 3, A: 255})
	_, err := inspectImage(context.Background(), path, 3)
	if err == nil || !strings.Contains(err.Error(), "exceeding limit 3") {
		t.Fatalf("expected pixel limit error, got %v", err)
	}
}

func TestRejectPageSizeBeyondPDFLimit(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "wide.png")
	output := filepath.Join(dir, "wide.pdf")
	writePNGSize(t, input, color.NRGBA{R: 1, G: 2, B: 3, A: 255}, 20000, 1)
	err := convertImages([]string{input}, output, convertOptions{maxPixels: 20000, dpi: 1})
	if err == nil || !strings.Contains(err.Error(), "14400-point PDF limit") {
		t.Fatalf("expected PDF page size error, got %v", err)
	}
}

func TestRejectUnsupportedAndMalformedImages(t *testing.T) {
	dir := t.TempDir()
	gifPath := filepath.Join(dir, "unsupported.gif")
	gifFile, err := os.Create(gifPath)
	if err != nil {
		t.Fatal(err)
	}
	gifImage := image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black})
	if err := gif.Encode(gifFile, gifImage, nil); err != nil {
		gifFile.Close()
		t.Fatal(err)
	}
	if err := gifFile.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectImage(context.Background(), gifPath, 100); err == nil || !strings.Contains(err.Error(), "unsupported image format") {
		t.Fatalf("expected unsupported format error, got %v", err)
	}

	badPNG := filepath.Join(dir, "broken.png")
	if err := os.WriteFile(badPNG, []byte("\x89PNG\r\n\x1a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "broken.pdf")
	if err := convertImages([]string{badPNG}, output, convertOptions{maxPixels: 100, dpi: 300}); err == nil {
		t.Fatal("expected malformed image to fail")
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("failed conversion left an output file: %v", err)
	}

	jpegPath := filepath.Join(dir, "truncated.jpg")
	writeJPEG(t, jpegPath, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	jpegData := readFile(t, jpegPath)
	if err := os.WriteFile(jpegPath, jpegData[:len(jpegData)-2], 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := inspectImage(context.Background(), jpegPath, 100); err == nil {
		t.Fatal("expected truncated JPEG data to fail validation")
	}
}

func TestOutputIsNotOverwritten(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input.jpg")
	output := filepath.Join(dir, "existing.pdf")
	writeJPEG(t, input, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	if err := os.WriteFile(output, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := convertImages([]string{input}, output, convertOptions{maxPixels: 100, dpi: 300}); err == nil {
		t.Fatal("expected existing output to be rejected")
	}
	if got := string(readFile(t, output)); got != "keep" {
		t.Fatalf("existing output changed: %q", got)
	}
}

func TestCancelledConversionRemovesTemporaryOutput(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "input.jpg")
	output := filepath.Join(dir, "cancelled.pdf")
	writeJPEG(t, input, color.RGBA{R: 1, G: 2, B: 3, A: 255})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := convertImagesContext(ctx, []string{input}, output, convertOptions{maxPixels: 100, dpi: 300})
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("expected cancellation error, got %v", err)
	}
	if _, err := os.Stat(output); !os.IsNotExist(err) {
		t.Fatalf("cancelled conversion left an output file: %v", err)
	}
	temps, err := filepath.Glob(filepath.Join(dir, ".img2pdf-*.tmp"))
	if err != nil {
		t.Fatal(err)
	}
	if len(temps) != 0 {
		t.Fatalf("cancelled conversion left temporary files: %v", temps)
	}
}

func TestRunRejectsImageCountOverLimit(t *testing.T) {
	err := run([]string{"-o", "ignored.pdf", "-max-images", "1", "one.jpg", "two.jpg"})
	if err == nil || !strings.Contains(err.Error(), "exceeds -max-images limit 1") {
		t.Fatalf("expected input count limit error, got %v", err)
	}
}

func TestRunManifestPreservesOrderAndSupportsUnicodePaths(t *testing.T) {
	dir := t.TempDir()
	jpegPath := filepath.Join(dir, "page 2.jpg")
	pngPath := filepath.Join(dir, "第1页.png")
	writeJPEG(t, jpegPath, color.RGBA{R: 220, G: 20, B: 30, A: 255})
	writePNGSize(t, pngPath, color.NRGBA{R: 10, G: 80, B: 180, A: 255}, 3, 2)

	manifestPath := filepath.Join(dir, "ordered images.json")
	manifest, err := json.Marshal([]string{pngPath, jpegPath})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifestPath, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "result.pdf")
	if err := run([]string{"-o", output, "-list", manifestPath}); err != nil {
		t.Fatal(err)
	}

	data := readFile(t, output)
	assertPDF(t, data, 2)
	firstAt := bytes.Index(data, []byte("/MediaBox [0 0 0.720000 0.480000]"))
	secondAt := bytes.Index(data, []byte("/MediaBox [0 0 0.480000 0.480000]"))
	if firstAt < 0 || secondAt < 0 || firstAt >= secondAt {
		t.Fatalf("manifest order was not preserved: first=%d second=%d", firstAt, secondAt)
	}
}

func TestRunRejectsInvalidManifestInput(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "images.json")
	output := filepath.Join(dir, "result.pdf")
	for _, test := range []struct {
		name string
		data string
		want string
	}{
		{name: "invalid json", data: "{", want: "invalid JSON array"},
		{name: "empty path", data: `[""]`, want: "entry 1 is empty"},
		{name: "empty list", data: `[]`, want: "at least one JPEG or PNG"},
	} {
		t.Run(test.name, func(t *testing.T) {
			if err := os.WriteFile(manifestPath, []byte(test.data), 0600); err != nil {
				t.Fatal(err)
			}
			err := run([]string{"-o", output, "-list", manifestPath})
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("expected error containing %q, got %v", test.want, err)
			}
		})
	}

	if err := os.WriteFile(manifestPath, []byte("[]"), 0600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"-o", output, "-list", manifestPath, "extra.jpg"})
	if err == nil || !strings.Contains(err.Error(), "cannot be combined") {
		t.Fatalf("expected manifest/positional conflict error, got %v", err)
	}

	file, err := os.Create(manifestPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := file.Truncate(maxManifestBytes + 1); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	err = run([]string{"-o", output, "-list", manifestPath})
	if err == nil || !strings.Contains(err.Error(), "manifest exceeds") {
		t.Fatalf("expected oversized manifest error, got %v", err)
	}
}

func TestRunRejectsManifestImageCountOverLimit(t *testing.T) {
	dir := t.TempDir()
	manifestPath := filepath.Join(dir, "images.json")
	manifest := []byte(`["one.jpg","two.jpg"]`)
	if err := os.WriteFile(manifestPath, manifest, 0600); err != nil {
		t.Fatal(err)
	}
	err := run([]string{"-o", filepath.Join(dir, "result.pdf"), "-max-images", "1", "-list", manifestPath})
	if err == nil || !strings.Contains(err.Error(), "exceeds -max-images limit 1") {
		t.Fatalf("expected manifest image count limit error, got %v", err)
	}
}

func assertPDF(t *testing.T, data []byte, pageCount int) {
	t.Helper()
	if !bytes.HasPrefix(data, []byte("%PDF-1.5")) || !bytes.HasSuffix(bytes.TrimSpace(data), []byte("%%EOF")) {
		t.Fatal("output does not have a PDF header and trailer")
	}
	if !bytes.Contains(data, []byte(fmt.Sprintf("/Count %d", pageCount))) {
		t.Fatalf("PDF page tree does not report %d pages", pageCount)
	}
	marker := []byte("startxref\n")
	at := bytes.LastIndex(data, marker)
	if at < 0 {
		t.Fatal("startxref is missing")
	}
	value := strings.TrimSpace(string(data[at+len(marker):]))
	offset, err := strconv.Atoi(value[:strings.IndexByte(value, '\n')])
	if err != nil {
		t.Fatalf("invalid startxref offset: %v", err)
	}
	if offset < 0 || offset+5 > len(data) || string(data[offset:offset+5]) != "xref\n" {
		t.Fatalf("startxref points to invalid offset %d", offset)
	}
}

func writeJPEG(t *testing.T, path string, pixel color.Color) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.Set(x, y, pixel)
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := jpeg.Encode(file, img, &jpeg.Options{Quality: 90}); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func writePNG(t *testing.T, path string, pixel color.Color) {
	writePNGSize(t, path, pixel, 2, 2)
}

func writePNGSize(t *testing.T, path string, pixel color.Color, width, height int) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.Set(x, y, pixel)
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func write16BitPNG(t *testing.T, path string) {
	t.Helper()
	img := image.NewNRGBA64(image.Rect(0, 0, 2, 2))
	for y := 0; y < 2; y++ {
		for x := 0; x < 2; x++ {
			img.SetNRGBA64(x, y, color.NRGBA64{R: 0x1234, G: 0x5678, B: 0x9abc, A: 0xdef0})
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func writeNoisePNG(t *testing.T, path string, width, height, seed int) {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			state := uint32((x+1)*73856093 ^ (y+1)*19349663 ^ seed*83492791)
			state ^= state << 13
			state ^= state >> 17
			state ^= state << 5
			v := state & 0xff
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(v), G: uint8(v ^ 0x5a), B: uint8((v * 7) & 0xff), A: 255})
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, img); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestConvertImagesWithMaxPDFBytesSplitsInSinglePass(t *testing.T) {
	dir := t.TempDir()
	inputs := make([]string, 4)
	for i := range inputs {
		inputs[i] = filepath.Join(dir, fmt.Sprintf("noise-%d.png", i))
		writeNoisePNG(t, inputs[i], 200, 200, i+1)
	}
	output := filepath.Join(dir, "merged.pdf")
	const limit = 120 * 1024
	parts, err := convertImagesPartsContext(context.Background(), inputs, output, convertOptions{
		maxPixels:   100000,
		dpi:         300,
		maxPDFBytes: limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) < 2 {
		t.Fatalf("expected multiple parts under limit %d, got %d", limit, len(parts))
	}
	var indices []int
	for i, part := range parts {
		if part.Size > limit {
			t.Fatalf("part %d size %d exceeds limit %d", i+1, part.Size, limit)
		}
		assertPDF(t, readFile(t, part.File), len(part.Pages))
		indices = append(indices, part.Pages...)
	}
	if len(indices) != len(inputs) {
		t.Fatalf("parts must cover all inputs: got %v", indices)
	}
	for i, idx := range indices {
		if idx != i {
			t.Fatalf("part page order must match input order: got %v", indices)
		}
	}
	reportBytes := readFile(t, filepath.Join(dir, "merged.parts.json"))
	var reported []pdfPart
	if err := json.Unmarshal(reportBytes, &reported); err != nil {
		t.Fatalf("invalid parts report: %v", err)
	}
	if len(reported) != len(parts) {
		t.Fatalf("parts report count mismatch: %d vs %d", len(reported), len(parts))
	}
	for i := range reported {
		if reported[i].File != parts[i].File || reported[i].Size != parts[i].Size {
			t.Fatalf("parts report entry %d mismatch", i)
		}
	}
}

func TestConvertImagesRejectsSinglePageOverMaxPDFBytes(t *testing.T) {
	dir := t.TempDir()
	input := filepath.Join(dir, "noise.png")
	writeNoisePNG(t, input, 120, 120, 1)
	output := filepath.Join(dir, "merged.pdf")
	_, err := convertImagesPartsContext(context.Background(), []string{input}, output, convertOptions{
		maxPixels:   100000,
		dpi:         300,
		maxPDFBytes: 1024,
	})
	if err == nil || !strings.Contains(err.Error(), "single image PDF exceeds") {
		t.Fatalf("expected single-page limit error, got %v", err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
