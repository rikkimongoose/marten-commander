package archive

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/bodgit/sevenzip"
)

const SevenZipFormat Format = "7z"

var sevenZipSignature = [...]byte{'7', 'z', 0xbc, 0xaf, 0x27, 0x1c}

// SevenZipDriver reads 7z archives without CGO or an external executable.
// MaxEntries bounds the in-memory index; zero uses the default extraction
// entry limit.
type SevenZipDriver struct{ MaxEntries uint64 }

func (SevenZipDriver) Format() Format { return SevenZipFormat }

func (SevenZipDriver) Probe(ctx context.Context, input Input) (Match, error) {
	if err := contextError(ctx); err != nil {
		return NoMatch, err
	}
	if input == nil || input.Size() < 0 {
		return NoMatch, fmt.Errorf("%w: invalid 7z input", ErrRead)
	}
	if input.Size() < int64(len(sevenZipSignature)) {
		return NoMatch, nil
	}
	var signature [len(sevenZipSignature)]byte
	n, err := input.ReadAt(signature[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return NoMatch, err
	}
	if n == len(signature) && signature == sevenZipSignature {
		return DefiniteMatch, nil
	}
	return NoMatch, nil
}

func (driver SevenZipDriver) Open(ctx context.Context, input Input) (BackendSession, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	reader, err := sevenzip.NewReader(input, input.Size())
	if err != nil {
		return nil, classifySevenZipError("open 7z", err)
	}
	maximum := driver.MaxEntries
	if maximum == 0 {
		maximum = DefaultExtractionLimits().MaxEntries
	}
	if uint64(len(reader.File)) > maximum {
		return nil, fmt.Errorf("%w: 7z index has %d entries, maximum %d", ErrLimitExceeded, len(reader.File), maximum)
	}
	backend := &sevenZipBackend{
		input: input, reader: reader, files: make(map[string]*sevenzip.File),
		entries: make([]ArchiveEntry, 0, len(reader.File)),
	}
	for _, file := range reader.File {
		if err := contextError(ctx); err != nil {
			return nil, err
		}
		entry, err := sevenZipArchiveEntry(file)
		if err != nil {
			return nil, err
		}
		canonical, err := NormalizePath(file.Name)
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrCorruptArchive, err)
		}
		backend.entries = append(backend.entries, entry)
		backend.files[canonical] = file
	}
	return backend, nil
}

func sevenZipArchiveEntry(file *sevenzip.File) (ArchiveEntry, error) {
	if file.UncompressedSize > math.MaxInt64 {
		return ArchiveEntry{}, pathError(file.Name, ErrInvalidMetadata)
	}
	mode := file.Mode()
	kind := EntryFile
	switch {
	case mode.IsDir():
		kind = EntryDirectory
	case mode&os.ModeSymlink != 0:
		kind = EntrySymlink
	case !mode.IsRegular():
		kind = EntrySpecial
	}
	entry := ArchiveEntry{Path: file.Name, Kind: kind, Extra: map[string]string{
		"7z.stream":     strconv.Itoa(file.Stream),
		"7z.crc32":      fmt.Sprintf("%08x", file.CRC32),
		"7z.attributes": fmt.Sprintf("%08x", file.Attributes),
	}}
	if kind == EntryFile {
		size := int64(file.UncompressedSize)
		entry.Size = &size
	}
	if !file.Modified.IsZero() {
		modified := file.Modified
		entry.ModifiedAt = &modified
	}
	return entry, nil
}

// RegisterSevenZip installs the pure-Go 7z driver.
func RegisterSevenZip(registry *Registry) error {
	if registry == nil {
		return fmt.Errorf("register 7z: %w", ErrUnsupportedFormat)
	}
	return registry.Register(SevenZipDriver{})
}

type sevenZipBackend struct {
	mu      sync.Mutex
	input   Input
	reader  *sevenzip.Reader
	entries []ArchiveEntry
	files   map[string]*sevenzip.File
	closed  bool
}

func (backend *sevenZipBackend) TotalCompressedSize() int64 { return backend.input.Size() }

func (backend *sevenZipBackend) Entries(ctx context.Context) ([]ArchiveEntry, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if backend.closed {
		return nil, ErrClosed
	}
	return append([]ArchiveEntry(nil), backend.entries...), nil
}

func (backend *sevenZipBackend) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	backend.mu.Lock()
	if backend.closed {
		backend.mu.Unlock()
		return nil, ErrClosed
	}
	file := backend.files[name]
	backend.mu.Unlock()
	if file == nil {
		return nil, pathError(name, ErrEntryNotFound)
	}
	reader, err := file.Open()
	if err != nil {
		return nil, classifySevenZipError("open "+name, err)
	}
	return newSevenZipStream(ctx, name, file, reader), nil
}

func (backend *sevenZipBackend) ReadFiles(ctx context.Context, names []string,
	consume func(string, io.Reader) error) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	backend.mu.Lock()
	if backend.closed {
		backend.mu.Unlock()
		return ErrClosed
	}
	wanted := make(map[string]struct{}, len(names))
	for _, name := range names {
		if backend.files[name] == nil {
			backend.mu.Unlock()
			return pathError(name, ErrEntryNotFound)
		}
		wanted[name] = struct{}{}
	}
	files := append([]*sevenzip.File(nil), backend.reader.File...)
	backend.mu.Unlock()
	for _, file := range files {
		if err := contextError(ctx); err != nil {
			return err
		}
		canonical, err := NormalizePath(file.Name)
		if err != nil {
			return fmt.Errorf("%w: %w", ErrCorruptArchive, err)
		}
		if _, selected := wanted[canonical]; !selected {
			continue
		}
		stream, err := file.Open()
		if err != nil {
			return classifySevenZipError("open "+canonical, err)
		}
		verified := newSevenZipStream(ctx, canonical, file, stream)
		consumeErr := consume(canonical, verified)
		closeErr := verified.Close()
		if consumeErr != nil || closeErr != nil {
			return errors.Join(consumeErr, closeErr)
		}
		delete(wanted, canonical)
	}
	if len(wanted) != 0 {
		return fmt.Errorf("%w: 7z batch omitted %d files", ErrCorruptArchive, len(wanted))
	}
	return nil
}

func (backend *sevenZipBackend) Close() error {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.closed = true
	backend.reader = nil
	backend.files = nil
	return nil
}

type sevenZipStream struct {
	ctx      context.Context
	name     string
	reader   io.ReadCloser
	hash     hash32
	expected uint32
	size     uint64
	read     uint64
	checked  bool
}

type hash32 interface {
	Write([]byte) (int, error)
	Sum32() uint32
}

func newSevenZipStream(ctx context.Context, name string, file *sevenzip.File, reader io.ReadCloser) io.ReadCloser {
	return &sevenZipStream{ctx: ctx, name: name, reader: reader, hash: crc32.NewIEEE(),
		expected: file.CRC32, size: file.UncompressedSize}
}

func (stream *sevenZipStream) Read(buffer []byte) (int, error) {
	if err := contextError(stream.ctx); err != nil {
		return 0, err
	}
	n, err := stream.reader.Read(buffer)
	if n > 0 {
		stream.read += uint64(n)
		_, _ = stream.hash.Write(buffer[:n])
	}
	if contextErr := contextError(stream.ctx); contextErr != nil {
		return n, contextErr
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, classifySevenZipError("read "+stream.name, err)
	}
	if errors.Is(err, io.EOF) && !stream.checked {
		stream.checked = true
		if stream.read != stream.size || (stream.expected != 0 || stream.size == 0) && stream.hash.Sum32() != stream.expected {
			return n, pathError(stream.name, fmt.Errorf("%w: 7z size or CRC mismatch", ErrCorruptArchive))
		}
	}
	return n, err
}

func (stream *sevenZipStream) Close() error { return stream.reader.Close() }

func classifySevenZipError(operation string, err error) error {
	if err == nil {
		return nil
	}
	var readErr *sevenzip.ReadError
	if errors.As(err, &readErr) && readErr.Encrypted {
		return fmt.Errorf("%w: %s: %v", ErrEncrypted, operation, err)
	}
	if strings.Contains(err.Error(), "unsupported compression algorithm") ||
		strings.Contains(err.Error(), "unsupported compression method") {
		return fmt.Errorf("%w: %s: %v", ErrUnsupportedCompression, operation, err)
	}
	return fmt.Errorf("%w: %s: %v", ErrCorruptArchive, operation, err)
}
