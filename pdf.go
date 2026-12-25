package main

import (
	"compress/zlib"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
)

const (
	pdfVersion        = "%PDF-1.5\n%\xE2\xE3\xCF\xD3\n"
	rasterChunkPixels = 8192
	maxPDFOffset      = 9_999_999_999
	// Conservative upper bounds for per-page PDF object overhead and xref/trailer tail.
	// Actual values are much smaller (~300B/page, ~130+40*pages bytes tail).
	pageObjectOverhead = 1024
	tailBaseBytes      = 256
	tailPerPageBytes   = 64
)

type convertOptions struct {
	maxPixels   int64
	dpi         int
	maxPDFBytes int64 // 0 = single PDF (legacy behavior)
}

type pdfPart struct {
	File  string `json:"file"`
	Size  int64  `json:"size"`
	Pages []int  `json:"pages"` // 0-based input indices, in original order
}

type activePart struct {
	file    *os.File
	tmpPath string
	writer  *pdfWriter
	pages   []int
}

type imageInfo struct {
	width            int
	height           int
	format           string
	colorSpace       string
	bitsPerComponent int
	decode           bool
}

type pdfWriter struct {
	file      *os.File
	offsets   []int64
	nextID    int
	pageIDs   []int
	pageCount int
}

func convertImages(inputs []string, output string, options convertOptions) (err error) {
	return convertImagesContext(context.Background(), inputs, output, options)
}

func convertImagesContext(ctx context.Context, inputs []string, output string, options convertOptions) error {
	_, err := convertImagesPartsContext(ctx, inputs, output, options)
	return err
}

// convertImagesPartsContext 按 maxPDFBytes 逐图判断边界并流式生成一个或多个 PDF part。
// 每张图片只检查/解码/压缩一次；PNG 的 zlib 压缩流在写入 PDF 前已生成，可精确预测添加该页后的最终 PDF 大小。
func convertImagesPartsContext(ctx context.Context, inputs []string, output string, options convertOptions) (result []pdfPart, err error) {
	if len(inputs) == 0 {
		return nil, errors.New("no input images")
	}
	if options.maxPixels < 1 || options.dpi < 1 || options.maxPDFBytes < 0 {
		return nil, errors.New("invalid conversion limits")
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return nil, fmt.Errorf("resolve output path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return nil, fmt.Errorf("create output directory: %w", err)
	}

	var parts []*activePart
	defer func() {
		var cleanupErr error
		for _, p := range parts {
			cleanupErr = errors.Join(cleanupErr, closeActivePartTemp(p))
		}
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean temporary PDF: %w", cleanupErr))
		}
	}()

	startPart := func() (*activePart, error) {
		temp, err := os.CreateTemp(filepath.Dir(output), ".img2pdf-*.tmp")
		if err != nil {
			return nil, fmt.Errorf("create temporary PDF: %w", err)
		}
		p := &activePart{file: temp, tmpPath: temp.Name(), writer: newPDFWriter(temp)}
		parts = append(parts, p)
		if _, err := io.WriteString(temp, pdfVersion); err != nil {
			return nil, fmt.Errorf("write PDF header: %w", err)
		}
		return p, nil
	}
	finishPart := func(p *activePart) error {
		if err := p.writer.finish(); err != nil {
			return fmt.Errorf("finish PDF: %w", err)
		}
		if err := p.file.Sync(); err != nil {
			return fmt.Errorf("sync PDF: %w", err)
		}
		if err := p.file.Close(); err != nil {
			p.file = nil
			return fmt.Errorf("close PDF: %w", err)
		}
		p.file = nil
		return nil
	}

	current, err := startPart()
	if err != nil {
		return nil, err
	}
	for index, input := range inputs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		info, err := inspectImage(ctx, input, options.maxPixels)
		if err != nil {
			return nil, fmt.Errorf("input %d (%s): %w", index+1, input, err)
		}
		pp, err := preparePageStreams(ctx, input, info)
		if err != nil {
			return nil, fmt.Errorf("input %d (%s): %w", index+1, input, err)
		}
		// 计算加入本页后最终 PDF 的保守上界（当前已写字节 + 本页流与对象开销 + xref/trailer 尾部）
		streamBytes := pp.colorLength + pp.alphaLength
		projected := current.writer.currentSize() + streamBytes + pageObjectOverhead +
			tailBaseBytes + tailPerPageBytes*(int64(current.writer.pageCount)+1)
		if options.maxPDFBytes > 0 && projected > options.maxPDFBytes {
			if current.writer.pageCount == 0 {
				cleanupPrepared(pp)
				return nil, fmt.Errorf("input %d (%s): single image PDF exceeds maxPdfSizeMB (%.2f MiB)",
					index+1, input, float64(options.maxPDFBytes)/(1024*1024))
			}
			if err := finishPart(current); err != nil {
				cleanupPrepared(pp)
				return nil, err
			}
			current, err = startPart()
			if err != nil {
				cleanupPrepared(pp)
				return nil, err
			}
		}
		writeErr := current.writePreparedPage(ctx, input, index, info, pp, options.dpi)
		cleanupPrepared(pp)
		if writeErr != nil {
			return nil, fmt.Errorf("input %d (%s): %w", index+1, input, writeErr)
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := finishPart(current); err != nil {
		return nil, err
	}

	// 发布：单 part（或未启用上限）写回 -o 指定路径；多 part 使用 <base>-1.pdf… + <base>.parts.json
	multi := len(parts) > 1
	base := strings.TrimSuffix(output, ".pdf")
	targets := make([]string, len(parts))
	if !multi {
		targets[0] = output
	} else {
		for i := range parts {
			targets[i] = fmt.Sprintf("%s-%d.pdf", base, i+1)
		}
	}
	reportPath := base + ".parts.json"
	for _, target := range targets {
		if _, err := os.Lstat(target); err == nil {
			return nil, fmt.Errorf("output already exists: %s", target)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("inspect output path: %w", err)
		}
	}
	if multi {
		if _, err := os.Lstat(reportPath); err == nil {
			return nil, fmt.Errorf("output already exists: %s", reportPath)
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("inspect report path: %w", err)
		}
	}

	result = make([]pdfPart, len(parts))
	published := []string{}
	defer func() {
		if err != nil {
			for _, p := range published {
				_ = os.Remove(p)
			}
		}
	}()
	for i, p := range parts {
		info, statErr := os.Stat(p.tmpPath)
		if statErr != nil {
			return nil, fmt.Errorf("stat temporary PDF: %w", statErr)
		}
		if err := os.Rename(p.tmpPath, targets[i]); err != nil {
			return nil, fmt.Errorf("publish PDF: %w", err)
		}
		p.tmpPath = ""
		published = append(published, targets[i])
		result[i] = pdfPart{File: targets[i], Size: info.Size(), Pages: append([]int(nil), p.pages...)}
	}
	if multi {
		reportBytes, marshalErr := json.Marshal(result)
		if marshalErr != nil {
			return nil, fmt.Errorf("encode parts report: %w", marshalErr)
		}
		if writeErr := os.WriteFile(reportPath, reportBytes, 0644); writeErr != nil {
			return nil, fmt.Errorf("write parts report: %w", writeErr)
		}
	}
	return result, nil
}

func closeActivePartTemp(p *activePart) error {
	if p == nil || p.tmpPath == "" {
		return nil
	}
	if p.file != nil {
		if err := p.file.Close(); err != nil {
			return err
		}
		p.file = nil
	}
	if err := os.Remove(p.tmpPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	p.tmpPath = ""
	return nil
}

type preparedPage struct {
	colorPath   string
	alphaPath   string
	colorLength int64
	alphaLength int64
}

func preparePageStreams(ctx context.Context, path string, info imageInfo) (preparedPage, error) {
	if !info.decode {
		stat, err := os.Stat(path)
		if err != nil {
			return preparedPage{}, err
		}
		return preparedPage{colorLength: stat.Size()}, nil
	}
	img, format, err := decodeImage(ctx, path)
	if err != nil {
		return preparedPage{}, err
	}
	if format != info.format || img.Bounds().Dx() != info.width || img.Bounds().Dy() != info.height {
		return preparedPage{}, errors.New("image header does not match decoded image")
	}
	colorPath, alphaPath, colorLength, alphaLength, err := spoolRaster(ctx, img, info.bitsPerComponent)
	if err != nil {
		return preparedPage{}, err
	}
	return preparedPage{
		colorPath: colorPath, alphaPath: alphaPath,
		colorLength: colorLength, alphaLength: alphaLength,
	}, nil
}

func cleanupPrepared(pp preparedPage) {
	for _, p := range []string{pp.colorPath, pp.alphaPath} {
		if p != "" {
			_ = os.Remove(p)
		}
	}
}

func (w *pdfWriter) currentSize() int64 {
	offset, err := w.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return 0
	}
	return offset
}

func inspectImage(ctx context.Context, path string, maxPixels int64) (imageInfo, error) {
	file, err := os.Open(path)
	if err != nil {
		return imageInfo{}, err
	}
	defer file.Close()

	stat, err := file.Stat()
	if err != nil {
		return imageInfo{}, fmt.Errorf("stat image: %w", err)
	}
	if !stat.Mode().IsRegular() {
		return imageInfo{}, errors.New("input is not a regular file")
	}
	if stat.Size() == 0 {
		return imageInfo{}, errors.New("input is empty")
	}
	config, format, err := image.DecodeConfig(contextReader{ctx: ctx, reader: file})
	if err != nil {
		return imageInfo{}, fmt.Errorf("read image header: %w", err)
	}
	if format != "jpeg" && format != "png" {
		return imageInfo{}, fmt.Errorf("unsupported image format %q; only JPEG and PNG are supported", format)
	}
	if config.Width < 1 || config.Height < 1 {
		return imageInfo{}, errors.New("image dimensions must be positive")
	}
	width, height := int64(config.Width), int64(config.Height)
	if width > maxPixels/height {
		return imageInfo{}, fmt.Errorf("image has %d x %d pixels, exceeding limit %d", config.Width, config.Height, maxPixels)
	}
	if config.Width > 20000 || config.Height > 20000 {
		return imageInfo{}, errors.New("image dimension exceeds the 20000-pixel limit")
	}

	info := imageInfo{
		width:            config.Width,
		height:           config.Height,
		format:           format,
		bitsPerComponent: 8,
	}
	if format == "png" {
		bitDepth, err := pngBitDepth(file)
		if err != nil {
			return imageInfo{}, err
		}
		info.bitsPerComponent = bitDepth
		info.decode = true
		return info, nil
	}
	switch config.ColorModel.Convert(color.Black).(type) {
	case color.Gray:
		info.colorSpace = "/DeviceGray"
	case color.YCbCr, color.RGBA, color.NRGBA:
		info.colorSpace = "/DeviceRGB"
	case color.CMYK:
		info.decode = true
	default:
		return imageInfo{}, fmt.Errorf("unsupported JPEG color model %T", config.ColorModel.Convert(color.Black))
	}
	if !info.decode {
		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return imageInfo{}, fmt.Errorf("rewind JPEG: %w", err)
		}
		decoded, decodedFormat, err := image.Decode(contextReader{ctx: ctx, reader: file})
		if err != nil {
			return imageInfo{}, fmt.Errorf("validate JPEG data: %w", err)
		}
		if decodedFormat != format || decoded.Bounds().Dx() != config.Width || decoded.Bounds().Dy() != config.Height {
			return imageInfo{}, errors.New("JPEG header does not match decoded image")
		}
	}
	return info, nil
}

func newPDFWriter(file *os.File) *pdfWriter {
	return &pdfWriter{
		file:    file,
		offsets: []int64{0, 0, 0},
		nextID:  3,
	}
}

func (w *pdfWriter) allocID() int {
	id := w.nextID
	w.nextID++
	w.offsets = append(w.offsets, 0)
	return id
}

func (w *pdfWriter) writeObject(id int, body func(io.Writer) error) error {
	offset, err := w.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if offset > maxPDFOffset {
		return errors.New("PDF exceeds the classic cross-reference offset limit")
	}
	w.offsets[id] = offset
	if _, err := fmt.Fprintf(w.file, "%d 0 obj\n", id); err != nil {
		return err
	}
	if err := body(w.file); err != nil {
		return err
	}
	_, err = io.WriteString(w.file, "\nendobj\n")
	return err
}

func (p *activePart) writePreparedPage(ctx context.Context, path string, inputIndex int, info imageInfo, pp preparedPage, dpi int) error {
	w := p.writer
	colorSpace := info.colorSpace
	filter := "/DCTDecode"
	if pp.colorPath != "" {
		colorSpace = "/DeviceRGB"
		filter = "/FlateDecode"
	}

	imageID := w.allocID()
	var alphaID int
	if pp.alphaPath != "" {
		alphaID = w.allocID()
	}
	contentID := w.allocID()
	pageID := w.allocID()

	imageFile := pp.colorPath
	imageLength := pp.colorLength
	if imageFile == "" {
		imageFile = path
	}
	if err := w.writeImageObject(ctx, imageID, imageFile, imageLength, info.width, info.height, colorSpace, info.bitsPerComponent, filter, alphaID); err != nil {
		return err
	}
	if alphaID != 0 {
		if err := w.writeImageObject(ctx, alphaID, pp.alphaPath, pp.alphaLength, info.width, info.height, "/DeviceGray", info.bitsPerComponent, "/FlateDecode", 0); err != nil {
			return err
		}
	}

	pageWidth := float64(info.width) * 72 / float64(dpi)
	pageHeight := float64(info.height) * 72 / float64(dpi)
	if pageWidth > 14400 || pageHeight > 14400 {
		return errors.New("page dimensions exceed the 14400-point PDF limit; increase -dpi")
	}
	content := fmt.Sprintf("q %.6f 0 0 %.6f 0 0 cm /Im0 Do Q\n", pageWidth, pageHeight)
	if err := w.writeObject(contentID, func(dst io.Writer) error {
		if _, err := fmt.Fprintf(dst, "<< /Length %d >>\nstream\n", len(content)); err != nil {
			return err
		}
		if _, err := io.WriteString(dst, content); err != nil {
			return err
		}
		_, err := io.WriteString(dst, "endstream")
		return err
	}); err != nil {
		return err
	}
	if err := w.writeObject(pageID, func(dst io.Writer) error {
		_, err := fmt.Fprintf(dst,
			"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 %.6f %.6f] /Resources << /XObject << /Im0 %d 0 R >> >> /Contents %d 0 R >>",
			pageWidth, pageHeight, imageID, contentID)
		return err
	}); err != nil {
		return err
	}
	w.pageIDs = append(w.pageIDs, pageID)
	w.pageCount++
	p.pages = append(p.pages, inputIndex)
	return nil
}

func decodeImage(ctx context.Context, path string) (image.Image, string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	img, format, err := image.Decode(contextReader{ctx: ctx, reader: file})
	if err != nil {
		return nil, "", fmt.Errorf("decode image: %w", err)
	}
	return img, format, nil
}

func pngBitDepth(file *os.File) (int, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("rewind PNG header: %w", err)
	}
	var header [26]byte
	if _, err := io.ReadFull(file, header[:]); err != nil {
		return 0, fmt.Errorf("read PNG header: %w", err)
	}
	if string(header[:8]) != "\x89PNG\r\n\x1a\n" || string(header[12:16]) != "IHDR" {
		return 0, errors.New("invalid PNG header")
	}
	if header[24] == 16 {
		return 16, nil
	}
	return 8, nil
}

func spoolRaster(ctx context.Context, img image.Image, bitDepth int) (colorPath, alphaPath string, colorLength, alphaLength int64, err error) {
	bytesPerChannel := bitDepth / 8
	rgbPixelBytes := 3 * bytesPerChannel
	alphaPixelBytes := bytesPerChannel
	colorFile, err := os.CreateTemp("", "img2pdf-color-*.z")
	if err != nil {
		return "", "", 0, 0, fmt.Errorf("create color spool: %w", err)
	}
	colorTempPath := colorFile.Name()
	colorPath = colorTempPath
	alphaTempPath := ""
	var alphaFile *os.File
	success := false
	defer func() {
		if success {
			return
		}
		var cleanupErr error
		if colorFile != nil {
			if closeErr := colorFile.Close(); closeErr != nil {
				cleanupErr = errors.Join(cleanupErr, closeErr)
			}
		}
		if alphaFile != nil {
			if closeErr := alphaFile.Close(); closeErr != nil {
				cleanupErr = errors.Join(cleanupErr, closeErr)
			}
		}
		for _, spoolPath := range []string{colorTempPath, alphaTempPath} {
			if spoolPath != "" {
				if removeErr := os.Remove(spoolPath); removeErr != nil && !os.IsNotExist(removeErr) {
					cleanupErr = errors.Join(cleanupErr, removeErr)
				}
			}
		}
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean raster spool files: %w", cleanupErr))
		}
	}()
	alphaFile, err = os.CreateTemp("", "img2pdf-alpha-*.z")
	if err != nil {
		return "", "", 0, 0, fmt.Errorf("create alpha spool: %w", err)
	}
	alphaTempPath = alphaFile.Name()
	alphaPath = alphaTempPath

	colorZip := zlib.NewWriter(colorFile)
	alphaZip := zlib.NewWriter(alphaFile)
	bounds := img.Bounds()
	rgb := make([]byte, rasterChunkPixels*rgbPixelBytes)
	alpha := make([]byte, rasterChunkPixels*alphaPixelBytes)
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		if err := ctx.Err(); err != nil {
			return "", "", 0, 0, err
		}
		for x := bounds.Min.X; x < bounds.Max.X; {
			count := bounds.Max.X - x
			if count > rasterChunkPixels {
				count = rasterChunkPixels
			}
			for i := 0; i < count; i++ {
				pixel := color.NRGBA64Model.Convert(img.At(x+i, y)).(color.NRGBA64)
				pos := i * rgbPixelBytes
				if bitDepth == 16 {
					rgb[pos], rgb[pos+1] = byte(pixel.R>>8), byte(pixel.R)
					rgb[pos+2], rgb[pos+3] = byte(pixel.G>>8), byte(pixel.G)
					rgb[pos+4], rgb[pos+5] = byte(pixel.B>>8), byte(pixel.B)
				} else {
					rgb[pos], rgb[pos+1], rgb[pos+2] = byte(pixel.R>>8), byte(pixel.G>>8), byte(pixel.B>>8)
				}
				alphaPos := i * alphaPixelBytes
				if bitDepth == 16 {
					alpha[alphaPos], alpha[alphaPos+1] = byte(pixel.A>>8), byte(pixel.A)
				} else {
					alpha[alphaPos] = byte(pixel.A >> 8)
				}
			}
			if _, err = colorZip.Write(rgb[:count*rgbPixelBytes]); err != nil {
				return "", "", 0, 0, fmt.Errorf("compress color pixels: %w", err)
			}
			if _, err = alphaZip.Write(alpha[:count*alphaPixelBytes]); err != nil {
				return "", "", 0, 0, fmt.Errorf("compress alpha pixels: %w", err)
			}
			x += count
		}
	}
	if err = colorZip.Close(); err != nil {
		return "", "", 0, 0, fmt.Errorf("finish color compression: %w", err)
	}
	if err = alphaZip.Close(); err != nil {
		return "", "", 0, 0, fmt.Errorf("finish alpha compression: %w", err)
	}
	if err = colorFile.Close(); err != nil {
		colorFile = nil
		return "", "", 0, 0, err
	}
	colorFile = nil
	if err = alphaFile.Close(); err != nil {
		alphaFile = nil
		return "", "", 0, 0, err
	}
	alphaFile = nil
	colorStat, err := os.Stat(colorPath)
	if err != nil {
		return "", "", 0, 0, err
	}
	alphaStat, err := os.Stat(alphaPath)
	if err != nil {
		return "", "", 0, 0, err
	}
	success = true
	return colorPath, alphaPath, colorStat.Size(), alphaStat.Size(), nil
}

func (w *pdfWriter) writeImageObject(ctx context.Context, id int, path string, length int64, width, height int, colorSpace string, bitDepth int, filter string, alphaID int) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return w.writeObject(id, func(dst io.Writer) error {
		if alphaID != 0 {
			if _, err := fmt.Fprintf(dst, "<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace %s /BitsPerComponent %d /Filter %s /SMask %d 0 R /Length %d >>\nstream\n", width, height, colorSpace, bitDepth, filter, alphaID, length); err != nil {
				return err
			}
		} else {
			if _, err := fmt.Fprintf(dst, "<< /Type /XObject /Subtype /Image /Width %d /Height %d /ColorSpace %s /BitsPerComponent %d /Filter %s /Length %d >>\nstream\n", width, height, colorSpace, bitDepth, filter, length); err != nil {
				return err
			}
		}
		if _, err := io.CopyN(dst, contextReader{ctx: ctx, reader: file}, length); err != nil {
			return fmt.Errorf("copy image stream: %w", err)
		}
		_, err := io.WriteString(dst, "\nendstream")
		return err
	})
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(buffer)
}

func (w *pdfWriter) finish() error {
	if w.pageCount == 0 {
		return errors.New("PDF has no pages")
	}
	if err := w.writeObject(2, func(dst io.Writer) error {
		if _, err := fmt.Fprintf(dst, "<< /Type /Pages /Count %d /Kids [", w.pageCount); err != nil {
			return err
		}
		for _, pageID := range w.pageIDs {
			if _, err := fmt.Fprintf(dst, "%d 0 R ", pageID); err != nil {
				return err
			}
		}
		_, err := io.WriteString(dst, "] >>")
		return err
	}); err != nil {
		return err
	}
	if err := w.writeObject(1, func(dst io.Writer) error {
		_, err := io.WriteString(dst, "<< /Type /Catalog /Pages 2 0 R >>")
		return err
	}); err != nil {
		return err
	}
	xrefOffset, err := w.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return err
	}
	if xrefOffset > maxPDFOffset {
		return errors.New("PDF exceeds the classic cross-reference offset limit")
	}
	if _, err := fmt.Fprintf(w.file, "xref\n0 %d\n0000000000 65535 f \n", len(w.offsets)); err != nil {
		return err
	}
	for id := 1; id < len(w.offsets); id++ {
		offset := w.offsets[id]
		if offset == 0 || offset > maxPDFOffset {
			return fmt.Errorf("invalid offset for PDF object %d", id)
		}
		if _, err := fmt.Fprintf(w.file, "%010d 00000 n \n", offset); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(w.file, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(w.offsets), xrefOffset)
	return err
}
