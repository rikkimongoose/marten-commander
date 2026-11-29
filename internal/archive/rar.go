package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"

	"github.com/nwaples/rardecode/v2"
)

const RARFormat Format = "rar"

const defaultRARMaxDictionarySize int64 = 256 << 20

var (
	rar4Signature = [...]byte{'R', 'a', 'r', '!', 0x1a, 0x07, 0x00}
	rar5Signature = [...]byte{'R', 'a', 'r', '!', 0x1a, 0x07, 0x01, 0x00}
)

// RARDriver reads single-volume RAR4 and RAR5 archives in pure Go.
// MaxDictionarySize bounds decoder memory; zero uses 256 MiB.
type RARDriver struct {
	MaxEntries        uint64
	MaxDictionarySize int64
}

func (RARDriver) Format() Format { return RARFormat }

func (RARDriver) Probe(ctx context.Context, input Input) (Match, error) {
	if err := contextError(ctx); err != nil {
		return NoMatch, err
	}
	version, err := probeRARVersion(input)
	if err != nil {
		return NoMatch, err
	}
	if version != 0 {
		return DefiniteMatch, nil
	}
	return NoMatch, nil
}

func probeRARVersion(input Input) (int, error) {
	if input == nil || input.Size() < 0 {
		return 0, fmt.Errorf("%w: invalid RAR input", ErrRead)
	}
	var signature [len(rar5Signature)]byte
	n, err := input.ReadAt(signature[:], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return 0, err
	}
	if n >= len(rar5Signature) && signature == rar5Signature {
		return 5, nil
	}
	if n >= len(rar4Signature) && string(signature[:len(rar4Signature)]) == string(rar4Signature[:]) {
		return 4, nil
	}
	return 0, nil
}

func (driver RARDriver) Open(ctx context.Context, input Input) (BackendSession, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	version, err := probeRARVersion(input)
	if err != nil {
		return nil, err
	}
	if version == 0 {
		return nil, ErrUnsupportedFormat
	}
	maximum := driver.MaxEntries
	if maximum == 0 {
		maximum = DefaultExtractionLimits().MaxEntries
	}
	maxDictionary := driver.MaxDictionarySize
	if maxDictionary == 0 {
		maxDictionary = defaultRARMaxDictionarySize
	}
	if maxDictionary < 256<<10 || maxDictionary > rardecode.DefaultMaxDictionarySize {
		return nil, fmt.Errorf("%w: invalid RAR dictionary limit %d", ErrInvalidMetadata, maxDictionary)
	}
	backend := &rarBackend{input: input, version: version, maxDictionary: maxDictionary}
	entries, err := backend.scan(ctx, nil, func(header *rardecode.FileHeader, _ io.Reader) error {
		if uint64(len(backend.entries)) >= maximum {
			return fmt.Errorf("%w: RAR index exceeds %d entries", ErrLimitExceeded, maximum)
		}
		entry, entryErr := rarArchiveEntry(header, version)
		if entryErr != nil {
			return entryErr
		}
		backend.entries = append(backend.entries, entry)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if entries != uint64(len(backend.entries)) {
		return nil, fmt.Errorf("%w: inconsistent RAR index", ErrCorruptArchive)
	}
	return backend, nil
}

func rarArchiveEntry(header *rardecode.FileHeader, version int) (ArchiveEntry, error) {
	if header.PackedSize < 0 || header.UnPackedSize < 0 && !header.UnKnownSize {
		return ArchiveEntry{}, pathError(header.Name, ErrInvalidMetadata)
	}
	kind := rarEntryKind(header)
	entry := ArchiveEntry{Path: header.Name, Kind: kind, LinkTarget: header.LinkTarget,
		Extra: map[string]string{
			"rar.version":    strconv.Itoa(version),
			"rar.host-os":    strconv.Itoa(int(header.HostOS)),
			"rar.attributes": strconv.FormatInt(header.Attributes, 16),
			"rar.solid":      strconv.FormatBool(header.Solid),
		}}
	if header.Encrypted || header.HeaderEncrypted {
		return ArchiveEntry{}, pathError(header.Name, ErrEncrypted)
	}
	if kind == EntryFile && !header.UnKnownSize {
		size := header.UnPackedSize
		entry.Size = &size
	}
	if kind == EntryFile && !header.Solid {
		compressed := header.PackedSize
		entry.CompressedSize = &compressed
	}
	if !header.ModificationTime.IsZero() {
		modified := header.ModificationTime
		entry.ModifiedAt = &modified
	}
	return entry, nil
}

func rarEntryKind(header *rardecode.FileHeader) EntryKind {
	if header.IsDir {
		return EntryDirectory
	}
	switch header.LinkType {
	case rardecode.LinkTypeUnixSymlink, rardecode.LinkTypeWindowsSymlink, rardecode.LinkTypeWindowsJunction:
		return EntrySymlink
	case rardecode.LinkTypeHardLink, rardecode.LinkTypeFileCopy:
		return EntryHardlink
	}
	mode := header.Mode()
	if mode&os.ModeSymlink != 0 {
		return EntrySymlink
	}
	if header.HostOS == rardecode.HostOSUnix {
		switch header.Attributes & 0xf000 {
		case 0x1000, 0x2000, 0x6000, 0xc000:
			return EntrySpecial
		}
	}
	return EntryFile
}

// RegisterRAR installs the pure-Go single-volume RAR4/RAR5 driver.
func RegisterRAR(registry *Registry) error {
	if registry == nil {
		return fmt.Errorf("register RAR: %w", ErrUnsupportedFormat)
	}
	return registry.Register(RARDriver{})
}

type rarBackend struct {
	mu            sync.Mutex
	input         Input
	version       int
	maxDictionary int64
	entries       []ArchiveEntry
	closed        bool
}

func (backend *rarBackend) TotalCompressedSize() int64 { return backend.input.Size() }

func (backend *rarBackend) Entries(ctx context.Context) ([]ArchiveEntry, error) {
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

func (backend *rarBackend) Open(ctx context.Context, name string) (io.ReadCloser, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	backend.mu.Lock()
	if backend.closed {
		backend.mu.Unlock()
		return nil, ErrClosed
	}
	backend.mu.Unlock()
	streamCtx, cancel := context.WithCancel(ctx)
	reader, err := backend.newReader(streamCtx)
	if err != nil {
		cancel()
		return nil, err
	}
	for {
		header, nextErr := reader.Next()
		if nextErr != nil {
			cancel()
			if errors.Is(nextErr, io.EOF) {
				return nil, pathError(name, ErrEntryNotFound)
			}
			return nil, classifyRARError("find "+name, nextErr)
		}
		canonical, normalizeErr := NormalizePath(header.Name)
		if normalizeErr != nil {
			cancel()
			return nil, fmt.Errorf("%w: %w", ErrCorruptArchive, normalizeErr)
		}
		if canonical != name {
			continue
		}
		if header.Encrypted || header.HeaderEncrypted {
			cancel()
			return nil, pathError(name, ErrEncrypted)
		}
		return &rarStream{ctx: streamCtx, cancel: cancel, reader: reader, name: name}, nil
	}
}

func (backend *rarBackend) ReadFiles(ctx context.Context, names []string,
	consume func(string, io.Reader) error) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	backend.mu.Lock()
	if backend.closed {
		backend.mu.Unlock()
		return ErrClosed
	}
	backend.mu.Unlock()
	wanted := make(map[string]struct{}, len(names))
	for _, name := range names {
		wanted[name] = struct{}{}
	}
	_, err := backend.scan(ctx, wanted, func(header *rardecode.FileHeader, reader io.Reader) error {
		canonical, normalizeErr := NormalizePath(header.Name)
		if normalizeErr != nil {
			return fmt.Errorf("%w: %w", ErrCorruptArchive, normalizeErr)
		}
		if _, selected := wanted[canonical]; !selected {
			return nil
		}
		if header.Encrypted || header.HeaderEncrypted {
			return pathError(canonical, ErrEncrypted)
		}
		if err := consume(canonical, &rarReadAdapter{ctx: ctx, reader: reader, name: canonical}); err != nil {
			return err
		}
		delete(wanted, canonical)
		return nil
	})
	if err != nil {
		return err
	}
	if len(wanted) != 0 {
		return fmt.Errorf("%w: RAR batch omitted %d files", ErrCorruptArchive, len(wanted))
	}
	return nil
}

func (backend *rarBackend) scan(ctx context.Context, wanted map[string]struct{},
	visit func(*rardecode.FileHeader, io.Reader) error) (uint64, error) {
	reader, err := backend.newReader(ctx)
	if err != nil {
		return 0, err
	}
	var count uint64
	for {
		if err := contextError(ctx); err != nil {
			return count, err
		}
		header, nextErr := reader.Next()
		if errors.Is(nextErr, io.EOF) {
			return count, nil
		}
		if nextErr != nil {
			return count, classifyRARError("read RAR header", nextErr)
		}
		count++
		if err := visit(header, reader); err != nil {
			return count, err
		}
		if wanted != nil && len(wanted) == 0 {
			return count, nil
		}
	}
}

func (backend *rarBackend) newReader(ctx context.Context) (*rardecode.Reader, error) {
	reader, err := rardecode.NewReader(&contextReader{ctx: ctx,
		reader: io.NewSectionReader(backend.input, 0, backend.input.Size())},
		rardecode.MaxDictionarySize(backend.maxDictionary))
	if err != nil {
		return nil, classifyRARError("open RAR", err)
	}
	return reader, nil
}

func (backend *rarBackend) Close() error {
	backend.mu.Lock()
	defer backend.mu.Unlock()
	backend.closed = true
	return nil
}

type rarStream struct {
	ctx    context.Context
	cancel context.CancelFunc
	reader io.Reader
	name   string
	once   sync.Once
}

func (stream *rarStream) Read(buffer []byte) (int, error) {
	return (&rarReadAdapter{ctx: stream.ctx, reader: stream.reader, name: stream.name}).Read(buffer)
}

func (stream *rarStream) Close() error {
	stream.once.Do(stream.cancel)
	return nil
}

type rarReadAdapter struct {
	ctx    context.Context
	reader io.Reader
	name   string
}

func (reader *rarReadAdapter) Read(buffer []byte) (int, error) {
	if err := contextError(reader.ctx); err != nil {
		return 0, err
	}
	n, err := reader.reader.Read(buffer)
	if contextErr := contextError(reader.ctx); contextErr != nil {
		return n, contextErr
	}
	if err != nil && !errors.Is(err, io.EOF) {
		return n, classifyRARError("read "+reader.name, err)
	}
	return n, err
}

func classifyRARError(operation string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, rardecode.ErrArchiveEncrypted), errors.Is(err, rardecode.ErrArchivedFileEncrypted),
		errors.Is(err, rardecode.ErrBadPassword):
		return fmt.Errorf("%w: %s: %v", ErrEncrypted, operation, err)
	case errors.Is(err, rardecode.ErrMultiVolume), errors.Is(err, rardecode.ErrFileNameRequired):
		return fmt.Errorf("%w: %s: %v", ErrMultiVolume, operation, err)
	case errors.Is(err, rardecode.ErrUnsupportedDecoder), errors.Is(err, rardecode.ErrUnknownDecoder),
		errors.Is(err, rardecode.ErrUnknownVersion), errors.Is(err, rardecode.ErrUnknownFilter),
		errors.Is(err, rardecode.ErrUnknownEncryptMethod), errors.Is(err, rardecode.ErrMultipleDecoders):
		return fmt.Errorf("%w: %s: %v", ErrUnsupportedCompression, operation, err)
	case errors.Is(err, rardecode.ErrDictionaryTooLarge), errors.Is(err, rardecode.ErrPlatformIntSize):
		return fmt.Errorf("%w: %s: %v", ErrLimitExceeded, operation, err)
	default:
		return fmt.Errorf("%w: %s: %v", ErrCorruptArchive, operation, err)
	}
}
