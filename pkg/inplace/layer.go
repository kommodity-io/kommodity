package inplace

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"

	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/klauspost/compress/zstd"
)

const (
	compressionMagicLength = 4
	zstdMaxWindow          = 64 << 20
)

const (
	gzipMagic = "\x1f\x8b"
	zstdMagic = "\x28\xb5\x2f\xfd"
)

// downloadError marks a failure to transfer a layer, as opposed to a problem with its content.
type downloadError struct {
	err error
}

func (e *downloadError) Error() string {
	return e.err.Error()
}

func (e *downloadError) Unwrap() error {
	return e.err
}

// stickyReader remembers the first read error, because the parsers above it replace errors with their own.
type stickyReader struct {
	reader io.Reader
	err    error
}

func (r *stickyReader) Read(buffer []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}

	count, err := r.reader.Read(buffer)
	r.err = err

	return count, err //nolint:wrapcheck // io.Reader implementations must return io.EOF unwrapped.
}

// scanLayer looks for the kernel image in one layer and returns what it says about itself. The boolean is false when
// the layer does not hold the file. The compressed layer is always read to the end, which verifies its digest, so a
// result is only returned for content that belongs to the image. Nothing is written to disk.
func scanLayer(layer v1.Layer, file string, maxUncompressed int64) (kernelImage, bool, error) {
	compressed, err := layer.Compressed()
	if err != nil {
		return kernelImage{}, false, &downloadError{err: err}
	}

	defer func() { _ = compressed.Close() }()

	download := &stickyReader{reader: compressed}

	kernel, found, scanErr := scanArchive(download, file, maxUncompressed)

	_, _ = io.Copy(io.Discard, download)

	if !errors.Is(download.err, io.EOF) {
		return kernelImage{}, false, &downloadError{err: download.err}
	}

	return kernel, found, scanErr
}

func scanArchive(compressed io.Reader, file string, maxUncompressed int64) (kernelImage, bool, error) {
	uncompressed, closeReader, err := decompress(compressed)
	if err != nil {
		return kernelImage{}, false, err
	}

	defer closeReader()

	limited := &io.LimitedReader{R: uncompressed, N: maxUncompressed}

	kernel, found, err := scanTar(tar.NewReader(limited), file)
	if err != nil && limited.N <= 0 {
		return kernelImage{}, false, fmt.Errorf("%w: more than %d bytes uncompressed", errLayerTooLarge, maxUncompressed)
	}

	return kernel, found, err
}

func decompress(compressed io.Reader) (io.Reader, func(), error) {
	buffered := bufio.NewReader(compressed)

	// A layer shorter than the magic number fails in the tar reader.
	magic, _ := buffered.Peek(compressionMagicLength)

	switch {
	case strings.HasPrefix(string(magic), gzipMagic):
		reader, err := gzip.NewReader(buffered)
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read gzip layer: %w", err)
		}

		return reader, func() { _ = reader.Close() }, nil
	case strings.HasPrefix(string(magic), zstdMagic):
		reader, err := zstd.NewReader(buffered,
			zstd.WithDecoderConcurrency(1),
			zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxWindow(zstdMaxWindow))
		if err != nil {
			return nil, nil, fmt.Errorf("failed to read zstd layer: %w", err)
		}

		return reader, reader.Close, nil
	default:
		return buffered, func() {}, nil
	}
}

func scanTar(archive *tar.Reader, file string) (kernelImage, bool, error) {
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return kernelImage{}, false, nil
		}

		if err != nil {
			return kernelImage{}, false, fmt.Errorf("failed to read image layer: %w", err)
		}

		if path.Clean("/"+header.Name) != "/"+file {
			continue
		}

		if header.Typeflag != tar.TypeReg {
			return kernelImage{}, false, errNotRegularFile
		}

		kernel, err := readKernelImage(archive)

		return kernel, true, err
	}
}
