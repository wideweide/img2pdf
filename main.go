package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
)

const (
	defaultMaxPixels = int64(12_000_000)
	defaultMaxImages = 10_000
	defaultDPI       = 300
	maxManifestBytes = int64(8 * 1024 * 1024)
)

func run(args []string) error {
	return runContext(context.Background(), args)
}

func runContext(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("img2pdf", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	output := flags.String("o", "", "output PDF path")
	manifest := flags.String("list", "", "JSON file containing ordered input image paths")
	maxPixels := flags.Int64("max-pixels", defaultMaxPixels, "maximum pixels allowed in each image")
	maxImages := flags.Int("max-images", defaultMaxImages, "maximum number of input images")
	dpi := flags.Int("dpi", defaultDPI, "image resolution used to set PDF page size")
	maxPdfSizeMB := flags.Float64("max-pdf-size-mb", 0, "maximum size in MiB for each generated PDF part (0 means single PDF)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if *output == "" {
		return fmt.Errorf("output path is required: use -o output.pdf")
	}
	if *maxPixels < 1 {
		return fmt.Errorf("-max-pixels must be greater than zero")
	}
	if *maxImages < 1 {
		return fmt.Errorf("-max-images must be greater than zero")
	}
	if *dpi < 1 || *dpi > 2400 {
		return fmt.Errorf("-dpi must be between 1 and 2400")
	}
	inputs := flags.Args()
	if *manifest != "" {
		if len(inputs) > 0 {
			return fmt.Errorf("-list cannot be combined with positional image paths")
		}
		var err error
		inputs, err = readManifest(*manifest)
		if err != nil {
			return fmt.Errorf("read input manifest: %w", err)
		}
	}
	if len(inputs) == 0 {
		return fmt.Errorf("at least one JPEG or PNG input is required")
	}
	if len(inputs) > *maxImages {
		return fmt.Errorf("input count %d exceeds -max-images limit %d", len(inputs), *maxImages)
	}
	var maxPDFBytes int64
	if *maxPdfSizeMB > 0 {
		maxPDFBytes = int64(*maxPdfSizeMB * 1024 * 1024)
		if maxPDFBytes <= 0 {
			return fmt.Errorf("-max-pdf-size-mb is too small")
		}
	}
	return convertImagesContext(ctx, inputs, *output, convertOptions{
		maxPixels:    *maxPixels,
		dpi:          *dpi,
		maxPDFBytes:  maxPDFBytes,
	})
}

func readManifest(path string) ([]string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.Size() > maxManifestBytes {
		return nil, fmt.Errorf("manifest exceeds %d bytes", maxManifestBytes)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var inputs []string
	if err := json.Unmarshal(data, &inputs); err != nil {
		return nil, fmt.Errorf("invalid JSON array: %w", err)
	}
	for i, input := range inputs {
		if input == "" {
			return nil, fmt.Errorf("entry %d is empty", i+1)
		}
	}
	return inputs, nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := runContext(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "img2pdf:", err)
		os.Exit(1)
	}
}
