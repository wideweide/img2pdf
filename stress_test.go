package main

import (
	"bytes"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestLargeJPEGWorkload(t *testing.T) {
	if os.Getenv("IMG2PDF_STRESS") != "1" {
		t.Skip("set IMG2PDF_STRESS=1 to run the 1000-image workload")
	}

	dir := t.TempDir()
	samplePath, sampleSize := makeJPEGNearSize(t, dir, 500_000)
	inputs := make([]string, 1000)
	sample, err := os.Open(samplePath)
	if err != nil {
		t.Fatal(err)
	}
	for i := range inputs {
		inputs[i] = filepath.Join(dir, fmt.Sprintf("page-%04d.jpg", i))
		target, err := os.Create(inputs[i])
		if err != nil {
			sample.Close()
			t.Fatal(err)
		}
		if _, err := sample.Seek(0, io.SeekStart); err != nil {
			target.Close()
			sample.Close()
			t.Fatal(err)
		}
		if _, err := io.Copy(target, sample); err != nil {
			target.Close()
			sample.Close()
			t.Fatal(err)
		}
		if err := target.Close(); err != nil {
			sample.Close()
			t.Fatal(err)
		}
	}
	if err := sample.Close(); err != nil {
		t.Fatal(err)
	}

	output := filepath.Join(dir, "large.pdf")
	if err := convertImages(inputs, output, convertOptions{
		maxPixels: defaultMaxPixels,
		dpi:       defaultDPI,
	}); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pages=%d input_bytes=%d output_bytes=%d", len(inputs), sampleSize*int64(len(inputs)), stat.Size())
}

func TestLargePNGWorkload(t *testing.T) {
	if os.Getenv("IMG2PDF_STRESS_PNG_GROUP") != "1" {
		t.Skip("set IMG2PDF_STRESS_PNG_GROUP=1 to run the 1000-image PNG workload")
	}

	dir := t.TempDir()
	samplePath, sampleSize := makePNGNearSize(t, dir)
	inputs := make([]string, 1000)
	sample, err := os.Open(samplePath)
	if err != nil {
		t.Fatal(err)
	}
	for i := range inputs {
		inputs[i] = filepath.Join(dir, fmt.Sprintf("page-%04d.png", i))
		target, err := os.Create(inputs[i])
		if err != nil {
			sample.Close()
			t.Fatal(err)
		}
		if _, err := sample.Seek(0, io.SeekStart); err != nil {
			target.Close()
			sample.Close()
			t.Fatal(err)
		}
		if _, err := io.Copy(target, sample); err != nil {
			target.Close()
			sample.Close()
			t.Fatal(err)
		}
		if err := target.Close(); err != nil {
			sample.Close()
			t.Fatal(err)
		}
	}
	if err := sample.Close(); err != nil {
		t.Fatal(err)
	}

	output := filepath.Join(dir, "large.pdf")
	if err := convertImages(inputs, output, convertOptions{
		maxPixels: defaultMaxPixels,
		dpi:       defaultDPI,
	}); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pages=%d input_bytes=%d output_bytes=%d", len(inputs), sampleSize*int64(len(inputs)), stat.Size())
}

func TestMaximumPixelPNGWorkload(t *testing.T) {
	if os.Getenv("IMG2PDF_STRESS_PNG") != "1" {
		t.Skip("set IMG2PDF_STRESS_PNG=1 to run the maximum-pixel PNG workload")
	}

	dir := t.TempDir()
	input := filepath.Join(dir, "maximum.png")
	pixels := image.NewNRGBA(image.Rect(0, 0, 4000, 3000))
	random := rand.New(rand.NewSource(20261216))
	if _, err := random.Read(pixels.Pix); err != nil {
		t.Fatal(err)
	}
	for i := 3; i < len(pixels.Pix); i += 4 {
		pixels.Pix[i] = 255
	}
	file, err := os.Create(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, pixels); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	pixels = nil
	runtime.GC()

	stat, err := os.Stat(input)
	if err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(dir, "maximum.pdf")
	if err := convertImages([]string{input}, output, convertOptions{
		maxPixels: defaultMaxPixels,
		dpi:       defaultDPI,
	}); err != nil {
		t.Fatal(err)
	}
	outputStat, err := os.Stat(output)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pages=1 input_bytes=%d pixels=12000000 output_bytes=%d", stat.Size(), outputStat.Size())
}

func makePNGNearSize(t *testing.T, dir string) (string, int64) {
	t.Helper()
	const width, height = 360, 360
	pixels := image.NewNRGBA(image.Rect(0, 0, width, height))
	random := rand.New(rand.NewSource(20261216))
	if _, err := random.Read(pixels.Pix); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "sample.png")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, pixels); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, stat.Size()
}

func makeJPEGNearSize(t *testing.T, dir string, target int) (string, int64) {
	t.Helper()
	const width, height = 768, 768
	pixels := image.NewRGBA(image.Rect(0, 0, width, height))
	random := rand.New(rand.NewSource(20261216))
	if _, err := random.Read(pixels.Pix); err != nil {
		t.Fatal(err)
	}
	for i := 3; i < len(pixels.Pix); i += 4 {
		pixels.Pix[i] = 255
	}

	var best []byte
	bestDifference := int(^uint(0) >> 1)
	for quality := 35; quality <= 100; quality += 5 {
		var encoded bytes.Buffer
		if err := jpeg.Encode(&encoded, pixels, &jpeg.Options{Quality: quality}); err != nil {
			t.Fatal(err)
		}
		difference := len(encoded.Bytes()) - target
		if difference < 0 {
			difference = -difference
		}
		if difference < bestDifference {
			bestDifference = difference
			best = append(best[:0], encoded.Bytes()...)
		}
	}
	path := filepath.Join(dir, "sample.jpg")
	if err := os.WriteFile(path, best, 0600); err != nil {
		t.Fatal(err)
	}
	return path, int64(len(best))
}
