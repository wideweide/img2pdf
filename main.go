package main

import (
	"context"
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
)

func run(args []string) error {
	return runContext(context.Background(), args)
}

func runContext(ctx context.Context, args []string) error {
	flags := flag.NewFlagSet("img2pdf", flag.ContinueOnError)
	flags.SetOutput(os.Stderr)
	output := flags.String("o", "", "output PDF path")
	maxPixels := flags.Int64("max-pixels", defaultMaxPixels, "maximum pixels allowed in each image")
	maxImages := flags.Int("max-images", defaultMaxImages, "maximum number of input images")
	dpi := flags.Int("dpi", defaultDPI, "image resolution used to set PDF page size")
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
	if len(inputs) == 0 {
		return fmt.Errorf("at least one JPEG or PNG input is required")
	}
	if len(inputs) > *maxImages {
		return fmt.Errorf("input count %d exceeds -max-images limit %d", len(inputs), *maxImages)
	}
	return convertImagesContext(ctx, inputs, *output, convertOptions{
		maxPixels: *maxPixels,
		dpi:       *dpi,
	})
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := runContext(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "img2pdf:", err)
		os.Exit(1)
	}
}
