package main

import (
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"os"
	"path/filepath"
)

const (
	pdfVersion        = "%PDF-1.5\n%\xE2\xE3\xCF\xD3\n"
	rasterChunkPixels = 8192
	maxPDFOffset      = 9_999_999_999
)

type convertOptions struct {
	maxPixels int64
	dpi       int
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

func convertImagesContext(ctx context.Context, inputs []string, output string, options convertOptions) (err error) {
	if len(inputs) == 0 {
		return errors.New("no input images")
	}
	if options.maxPixels < 1 || options.dpi < 1 {
		return errors.New("invalid conversion limits")
	}
	output, err = filepath.Abs(output)
	if err != nil {
		return fmt.Errorf("resolve output path: %w", err)
	}
	if _, err := os.Lstat(output); err == nil {
		return fmt.Errorf("output already exists: %s", output)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("inspect output path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(output), 0755); err != nil {
		return fmt.Errorf("create output directory: %w", err)
	}
	temp, err := os.CreateTemp(filepath.Dir(output), ".img2pdf-*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary PDF: %w", err)
	}
	tempPath := temp.Name()
	defer func() {
		var cleanupErr error
		if temp != nil {
			if closeErr := temp.Close(); closeErr != nil {
				cleanupErr = errors.Join(cleanupErr, closeErr)
			}
		}
		if tempPath != "" {
			if removeErr := os.Remove(tempPath); removeErr != nil && !os.IsNotExist(removeErr) {
				cleanupErr = errors.Join(cleanupErr, removeErr)
			}
		}
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("clean temporary PDF: %w", cleanupErr))
		}
	}()

	writer := newPDFWriter(temp)
	if _, err := io.WriteString(temp, pdfVersion); err != nil {
		return fmt.Errorf("write PDF header: %w", err)
	}
	for index, input := range inputs {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := inspectImage(ctx, input, options.maxPixels)
		if err != nil {
			return fmt.Errorf("input %d (%s): %w", index+1, input, err)
		}
		if err := writer.writeImagePage(ctx, input, info, options.dpi); err != nil {
			return fmt.Errorf("input %d (%s): %w", index+1, input, err)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := writer.finish(); err != nil {
		return fmt.Errorf("finish PDF: %w", err)
	}
	if err := temp.Sync(); err != nil {
		return fmt.Errorf("sync PDF: %w", err)
	}
	if err := temp.Close(); err != nil {
		temp = nil
		return fmt.Errorf("close PDF: %w", err)
	}
	temp = nil
	if err := os.Rename(tempPath, output); err != nil {
		return fmt.Errorf("publish PDF: %w", err)
	}
	tempPath = ""
	return nil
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

func (w *pdfWriter) writeImagePage(ctx context.Context, path string, info imageInfo, dpi int) (err error) {
	var colorPath, alphaPath string
	var colorLength, alphaLength int64
	colorSpace := info.colorSpace
	filter := "/DCTDecode"
	defer func() {
		var cleanupErr error
		for _, spoolPath := range []string{colorPath, alphaPath} {
			if spoolPath != "" {
				if removeErr := os.Remove(spoolPath); removeErr != nil && !os.IsNotExist(removeErr) {
					cleanupErr = errors.Join(cleanupErr, removeErr)
				}
			}
		}
		if cleanupErr != nil {
			err = errors.Join(err, fmt.Errorf("remove image spool files: %w", cleanupErr))
		}
	}()

	if info.decode {
		img, format, err := decodeImage(ctx, path)
		if err != nil {
			return err
		}
		if format != info.format || img.Bounds().Dx() != info.width || img.Bounds().Dy() != info.height {
			return errors.New("image header does not match decoded image")
		}
		colorPath, alphaPath, colorLength, alphaLength, err = spoolRaster(ctx, img, info.bitsPerComponent)
		if err != nil {
			return err
		}
		colorSpace = "/DeviceRGB"
		filter = "/FlateDecode"
	}

	imageID := w.allocID()
	var alphaID int
	if alphaPath != "" {
		alphaID = w.allocID()
	}
	contentID := w.allocID()
	pageID := w.allocID()

	imageFile := colorPath
	imageLength := colorLength
	if imageFile == "" {
		imageFile = path
		stat, err := os.Stat(path)
		if err != nil {
			return err
		}
		imageLength = stat.Size()
	}
	if err := w.writeImageObject(ctx, imageID, imageFile, imageLength, info.width, info.height, colorSpace, info.bitsPerComponent, filter, alphaID); err != nil {
		return err
	}
	if alphaID != 0 {
		if err := w.writeImageObject(ctx, alphaID, alphaPath, alphaLength, info.width, info.height, "/DeviceGray", info.bitsPerComponent, "/FlateDecode", 0); err != nil {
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
