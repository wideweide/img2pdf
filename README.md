# img2pdf

`img2pdf` is a standalone Go CLI that combines ordered JPEG/JPG and PNG inputs
into one or more size-bounded PDF parts. It has no third-party Go dependencies and processes one image at a
time.

## Resource limits and format behavior

- The default limit is 12,000,000 pixels per image, 20,000 pixels per dimension,
  and 10,000 input images. These can be adjusted with flags, except the
  dimension limit which is fixed.
- JPEG is decoded one image at a time for validation, then its original
  compressed stream is copied into the PDF. CMYK JPEGs are decoded and
  re-encoded as RGB.
- PNG is decoded one image at a time, then its RGB and alpha samples are
  compressed to temporary files and streamed into the PDF. Peak memory is
  therefore bounded by the largest accepted decoded image plus Go runtime and
  fixed buffers, not by total PDF size. A 16-bit PNG can use substantially more
  memory than a 8-bit image with the same dimensions.
- The PDF writer streams page content and image streams to disk. It retains
  cross-reference offsets and page references, so metadata grows with page
  count. It does not keep the complete PDF or all image bytes in memory.
- PNG color profiles are not preserved. 8-bit PNG samples remain 8-bit; 16-bit
  samples remain 16-bit. Alpha is represented by a soft mask. Page dimensions
  use the configured DPI (300 by default).
- The output is first written to a temporary file beside the requested output,
  then renamed after successful completion. PNG conversion also uses temporary
  spool files; they are removed after each page or on failure.
- Ctrl+C cancels work between image rows/pages and removes partial output and
  spool files.

The limits make resource use bounded for configured inputs; they do not
guarantee a universal peak such as 15 MB. Representative workloads must be
measured on each target platform. The repository does not yet include
production-scale measurements.

### Local synthetic measurements

Measured with Go 1.20.14 on Linux amd64 using `/usr/bin/time -v`:

| Workload | Input | PDF output | Peak RSS | Elapsed |
| --- | ---: | ---: | ---: | ---: |
| 1,000 JPEG pages | 529,118,000 bytes | 529,608,052 bytes | 68,752 KiB | 30.74 s |
| 1,000 PNG pages | 519,168,000 bytes | 519,282,052 bytes | 72,916 KiB | 39.87 s |
| One maximum-size PNG (12 MP) | 36,027,246 bytes | 36,023,611 bytes | 102,616 KiB | 5.32 s |

These are synthetic local Linux amd64 results, not production or Windows/ARM64
measurements. The stress tests include fixture generation in the measured test
process; the maximum-size PNG case therefore includes image encoding memory.
The 1,000-page tests reuse one generated noise image per format, so they measure
page count and byte volume rather than production image diversity.
The tests are opt-in:

```sh
IMG2PDF_STRESS=1 /usr/bin/time -v go test -run '^TestLargeJPEGWorkload$' -v -count=1
IMG2PDF_STRESS_PNG_GROUP=1 /usr/bin/time -v go test -run '^TestLargePNGWorkload$' -v -count=1
IMG2PDF_STRESS_PNG=1 /usr/bin/time -v go test -run '^TestMaximumPixelPNGWorkload$' -v -count=1
```

## Usage

Input arguments are processed in the order provided:

```sh
img2pdf -o bundle.pdf page-001.jpg page-002.png page-003.jpg
```

For long Windows command lines, provide the ordered paths in a JSON array:

```json
["page 001.jpg", "page 002.png", "page 003.jpg"]
```

```sh
img2pdf -o bundle.pdf -list images.json
```

`-list` cannot be combined with positional image paths. Paths are interpreted
relative to the process working directory, and JSON array order is PDF page
order. The manifest is limited to 8 MiB to bound path-list memory; the default
10,000-image limit still applies.

Available limits:

```sh
img2pdf -o bundle.pdf \
  -max-pixels 12000000 \
  -max-images 10000 \
  -dpi 300 \
  -max-pdf-size-mb 80 \
  page-001.jpg page-002.png
```

`-max-pdf-size-mb` (default `0`, meaning one PDF with no size cap) bounds each
generated PDF part. The writer checks the exact projected final size (including
the already-compressed PNG stream length and xref/trailer overhead) before
adding each page, so every image is decoded/compressed only once and each
part stays under the limit. If the limit is exceeded, `bundle-1.pdf`,
`bundle-2.pdf`, … and `bundle.parts.json` (an array of
`{file, size, pages}` with 0-based input indices) are written in input order.
A single image whose PDF would exceed the limit fails explicitly.

The CLI rejects an existing output file rather than overwriting it. Inputs are
identified by their contents; file extensions do not determine their format.

## Build and test

The project targets Go 1.20.14, the final Go release that runs on Windows 7.
Go 1.20 is outside the Go project's supported release window; this is an
accepted compatibility trade-off for this project, not a claim that the
toolchain receives security fixes.

```sh
go test ./...
CGO_ENABLED=0 go build -trimpath -o img2pdf .
```

GitHub Actions builds versioned binaries and SHA-256 files for Linux `386`,
`amd64`, and `arm64`, and Windows `386` and `amd64`. Every workflow run
publishes downloadable artifacts; pushing a `v*` tag also publishes the files
as GitHub Release assets. For manual deployment, download the matching OS and
architecture binary and its `.sha256` file, verify the checksum, and place the
binary in the configured smjk_git directory.

Cross-compilation is not evidence of runtime compatibility. Windows 7 execution
and Linux 386/ARM64 resource measurements still require those real environments.
