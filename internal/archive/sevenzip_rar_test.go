package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/nwaples/rardecode/v2"
)

func TestSevenZipSolidMetadataUnicodeAndBatchExtraction(t *testing.T) {
	data := decodeBase64(t, sevenZipSolidFixture)
	input := &trackingArchiveInput{data: slices.Clone(data)}
	session, err := NewStandardSource(InputOpenerFunc(func(context.Context, string) (Input, error) {
		return input, nil
	})).Open(context.Background(), "solid.7z")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if session.Format() != SevenZipFormat {
		t.Fatalf("format=%q", session.Format())
	}
	if _, ok := session.(ArchiveBatchSession); !ok {
		t.Fatal("7z session does not expose batch streaming")
	}
	root, err := session.ReadDir(context.Background(), "/")
	if err != nil || !reflect.DeepEqual(entryNames(root), []string{"nested", "папка с пробелом"}) {
		t.Fatalf("root=%+v error=%v", root, err)
	}
	empty, err := session.Stat(context.Background(), "/папка с пробелом/пусто")
	if err != nil || empty.Kind != EntryDirectory || empty.RawPath != "папка с пробелом/пусто/" {
		t.Fatalf("empty=%+v error=%v", empty, err)
	}
	unicode, err := session.Stat(context.Background(), "/папка с пробелом/файл.txt")
	if err != nil || unicode.Kind != EntryFile || unicode.Size == nil || *unicode.Size != 34 ||
		unicode.Extra["7z.stream"] != "0" {
		t.Fatalf("unicode=%+v error=%v", unicode, err)
	}
	stream, err := session.Open(context.Background(), unicode.Path)
	if err != nil {
		t.Fatal(err)
	}
	contents, readErr := io.ReadAll(stream)
	closeErr := stream.Close()
	if readErr != nil || closeErr != nil || string(contents) != "кириллица и Unicode ✓\n" {
		t.Fatalf("contents=%q read=%v close=%v", contents, readErr, closeErr)
	}

	input.resetTracking()
	destination := newFakeDestination()
	report, err := NewDefaultExtractor().Extract(context.Background(), session, destination, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, bytesRead, starts := input.trackingStats()
	if report.BytesWritten != 121 || bytesRead > int64(len(data))*2 || starts > 1 {
		t.Fatalf("report=%+v compressed reads=%d starts=%d archive=%d", report, bytesRead, starts, len(data))
	}
	if got := string(destination.files["папка с пробелом/файл.txt"]); got != "кириллица и Unicode ✓\n" {
		t.Fatalf("extracted unicode=%q", got)
	}
}

func TestSevenZipLargeFileLimitsCancellationCorruptionAndEncryption(t *testing.T) {
	large := decodeBase64(t, sevenZipLargeFixture)
	session := openStandardBytes(t, large)
	limits := DefaultExtractionLimits()
	limits.MaxExpansionRatio = 10_000
	extractor, err := NewExtractor(limits)
	if err != nil {
		t.Fatal(err)
	}
	destination := newFakeDestination()
	destination.countOnly = true
	report, err := extractor.Extract(context.Background(), session, destination, nil)
	if err != nil || report.BytesWritten != 2<<20 || destination.active != 0 {
		t.Fatalf("report=%+v active=%d error=%v", report, destination.active, err)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	for name, fixture := range map[string]string{
		"encrypted":   sevenZipEncryptedFixture,
		"unsupported": sevenZipUnsupportedFixture,
	} {
		t.Run(name, func(t *testing.T) {
			data := decodeBase64(t, fixture)
			session, openErr := openStandardBytesError(data)
			if name == "encrypted" {
				if session != nil {
					_ = session.Close()
				}
				if !errors.Is(openErr, ErrEncrypted) {
					t.Fatalf("encrypted error=%v", openErr)
				}
				return
			}
			if openErr != nil {
				t.Fatal(openErr)
			}
			defer session.Close()
			destination := newFakeDestination()
			_, extractErr := NewDefaultExtractor().Extract(context.Background(), session, destination, nil)
			if !errors.Is(extractErr, ErrUnsupportedCompression) || destination.active != 0 || len(destination.files) != 0 {
				t.Fatalf("unsupported error=%v active=%d files=%v", extractErr, destination.active, destination.files)
			}
		})
	}
	dataEncrypted, openErr := openStandardBytesError(decodeBase64(t, sevenZipDataEncryptedFixture))
	if openErr != nil {
		t.Fatal(openErr)
	}
	dataEncryptedDestination := newFakeDestination()
	_, extractErr := NewDefaultExtractor().Extract(context.Background(), dataEncrypted, dataEncryptedDestination, nil)
	_ = dataEncrypted.Close()
	if !errors.Is(extractErr, ErrEncrypted) || dataEncryptedDestination.active != 0 ||
		len(dataEncryptedDestination.files) != 0 {
		t.Fatalf("data encryption error=%v active=%d files=%v", extractErr,
			dataEncryptedDestination.active, dataEncryptedDestination.files)
	}

	corrupt := slices.Clone(large)
	corrupt[80] ^= 0x40
	corruptSession, openErr := openStandardBytesError(corrupt)
	if openErr == nil {
		destination := newFakeDestination()
		_, openErr = extractor.Extract(context.Background(), corruptSession, destination, nil)
		_ = corruptSession.Close()
		if destination.active != 0 || len(destination.files) != 0 {
			t.Fatalf("corrupt archive published data: active=%d files=%v", destination.active, destination.files)
		}
	}
	if !errors.Is(openErr, ErrCorruptArchive) {
		t.Fatalf("corruption error=%v", openErr)
	}

	cancelSession := openStandardBytes(t, large)
	defer cancelSession.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancelDestination := newFakeDestination()
	cancelDestination.cancelOnWrite, cancelDestination.cancel = true, cancel
	_, err = extractor.Extract(ctx, cancelSession, cancelDestination, nil)
	if !errors.Is(err, context.Canceled) || cancelDestination.active != 0 || len(cancelDestination.files) != 0 {
		t.Fatalf("cancel error=%v active=%d files=%v", err, cancelDestination.active, cancelDestination.files)
	}
}

func TestSevenZipSolidMassExtractionUsesOnePassAndBoundedMemory(t *testing.T) {
	data := decodeBase64(t, sevenZipManyFixture)
	input := &trackingArchiveInput{data: slices.Clone(data)}
	session, err := NewStandardSource(InputOpenerFunc(func(context.Context, string) (Input, error) {
		return input, nil
	})).Open(context.Background(), "many-solid.7z")
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	input.resetTracking()
	destination := newFakeDestination()
	destination.countOnly = true
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	started := time.Now()
	report, err := NewDefaultExtractor().Extract(context.Background(), session, destination, nil)
	duration := time.Since(started)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	_, bytesRead, starts := input.trackingStats()
	allocated := after.TotalAlloc - before.TotalAlloc
	if report.BytesWritten != 100*4096 || len(report.Extracted) != 100 || starts > 1 ||
		bytesRead > int64(len(data))*3 || allocated > 64<<20 {
		t.Fatalf("report=%+v reads=%d starts=%d allocated=%d duration=%s archive=%d",
			report, bytesRead, starts, allocated, duration, len(data))
	}
	t.Logf("100-file solid 7z: one batch pass, %d compressed bytes, %d allocated bytes, %s",
		bytesRead, allocated, duration)
}

func TestRAR4RAR5SolidUnicodeLinksAndChecksums(t *testing.T) {
	for name, fixture := range map[string]string{"rar4": rar4Fixture, "rar5-solid": rar5SolidFixture} {
		t.Run(name, func(t *testing.T) {
			data := decodeBase64(t, fixture)
			input := &trackingArchiveInput{data: slices.Clone(data)}
			session, err := NewStandardSource(InputOpenerFunc(func(context.Context, string) (Input, error) {
				return input, nil
			})).Open(context.Background(), name)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()
			if session.Format() != RARFormat {
				t.Fatalf("format=%q", session.Format())
			}
			if _, ok := session.(ArchiveBatchSession); !ok {
				t.Fatal("RAR session does not expose batch streaming")
			}
			input.resetTracking()
			destination := newFakeDestination()
			report, err := NewDefaultExtractor().Extract(context.Background(), session, destination, nil)
			if err != nil {
				t.Fatal(err)
			}
			if name == "rar4" {
				if string(destination.files["rar"]) != "unarr\n" || report.BytesWritten != 6 {
					t.Fatalf("RAR4 report=%+v files=%v", report, destination.files)
				}
				return
			}
			_, bytesRead, starts := input.trackingStats()
			if starts != 1 || bytesRead > int64(len(data))*3 || report.BytesWritten != 4*4096 {
				t.Fatalf("RAR5 report=%+v reads=%d starts=%d archive=%d", report, bytesRead, starts, len(data))
			}
			t.Logf("4-file solid RAR5: one sequential pass, %d compressed bytes from %d-byte archive",
				bytesRead, len(data))
			wantHashes := map[string][32]byte{
				"test1.bin": mustSHA256(t, "7d89f86f9f69d744ffff3fc043e15bf89fc3ffc134ffcbb31d164a99bb8b67b0"),
				"test2.bin": mustSHA256(t, "f81e6fceeeab366306b23466bf6bb3aac2875e0906dc20a8652be0696ceb15a2"),
				"test3.bin": mustSHA256(t, "5e621f2b6ce8fed758c3df8221f994eda55d1e432c7cc4349c34a30ec2e1c43d"),
				"test4.bin": mustSHA256(t, "2627f40180217252956edb9a426e8d3e344adaf89019d3bccbe04f6c3416dcdd"),
			}
			for file, want := range wantHashes {
				if got := sha256.Sum256(destination.files[file]); got != want {
					t.Fatalf("%s SHA-256=%x", file, got)
				}
			}
		})
	}

	unicode := openStandardBytes(t, decodeBase64(t, rar5UnicodeFixture))
	defer unicode.Close()
	entry, err := unicode.Stat(context.Background(), "/👋🌎.txt")
	if err != nil || entry.RawPath != "👋🌎.txt" || entry.Size == nil || *entry.Size != 13 {
		t.Fatalf("unicode entry=%+v error=%v", entry, err)
	}
	nested := openStandardBytes(t, decodeBase64(t, rarNestedFixture))
	defer nested.Close()
	children, err := nested.ReadDir(context.Background(), "/testdir")
	if err != nil || !reflect.DeepEqual(entryNames(children), []string{"test.txt"}) {
		t.Fatalf("nested children=%+v error=%v", children, err)
	}
	empty, err := nested.Stat(context.Background(), "/testemptydir")
	if err != nil || empty.Kind != EntryDirectory {
		t.Fatalf("RAR empty directory=%+v error=%v", empty, err)
	}
	nestedStream, err := nested.Open(context.Background(), "/testdir/test.txt")
	if err != nil {
		t.Fatal(err)
	}
	nestedContents, readErr := io.ReadAll(nestedStream)
	closeErr := nestedStream.Close()
	if readErr != nil || closeErr != nil || string(nestedContents) != "test text file\r\n" {
		t.Fatalf("nested contents=%q read=%v close=%v", nestedContents, readErr, closeErr)
	}

	links := openStandardBytes(t, decodeBase64(t, rar5LinksFixture))
	defer links.Close()
	for path, kind := range map[string]EntryKind{
		"/symlink.txt": EntrySymlink, "/dirlink": EntrySymlink,
	} {
		entry, err := links.Stat(context.Background(), path)
		if err != nil || entry.Kind != kind || entry.LinkTarget == "" {
			t.Fatalf("%s entry=%+v error=%v", path, entry, err)
		}
	}
	destination := newFakeDestination()
	_, err = NewDefaultExtractor().Extract(context.Background(), links, destination, nil)
	if !errors.Is(err, ErrUnsupportedEntry) || destination.active != 0 || len(destination.files) != 0 {
		t.Fatalf("links error=%v active=%d files=%v", err, destination.active, destination.files)
	}
	selectedDestination := newFakeDestination()
	_, err = NewDefaultExtractor().ExtractSelected(context.Background(), links, selectedDestination, nil,
		[]string{"/file.txt"}, nil)
	if !errors.Is(err, ErrUnsupportedEntry) || selectedDestination.active != 0 || len(selectedDestination.files) != 0 {
		t.Fatalf("selected links error=%v active=%d files=%v", err, selectedDestination.active, selectedDestination.files)
	}
	hardlinks := openStandardBytes(t, decodeBase64(t, rar5HardlinkFixture))
	defer hardlinks.Close()
	hardlink, err := hardlinks.Stat(context.Background(), "/hardlink.txt")
	if err != nil || hardlink.Kind != EntryHardlink || hardlink.LinkTarget != "file.txt" {
		t.Fatalf("hardlink=%+v error=%v", hardlink, err)
	}
}

func TestRAREncryptionTruncationLimitsCancellationAndKinds(t *testing.T) {
	if session, err := openStandardBytesError(decodeBase64(t, rar5EncryptedFixture)); session != nil || !errors.Is(err, ErrEncrypted) {
		if session != nil {
			_ = session.Close()
		}
		t.Fatalf("encrypted session=%v error=%v", session, err)
	}
	if session, err := openStandardBytesError(decodeBase64(t, rar5MultiVolumeFixture)); session != nil || !errors.Is(err, ErrMultiVolume) {
		if session != nil {
			_ = session.Close()
		}
		t.Fatalf("multi-volume session=%v error=%v", session, err)
	}
	openCtx, cancelOpen := context.WithCancel(context.Background())
	openInput := &trackingArchiveInput{data: decodeBase64(t, rar5SolidFixture)}
	openInput.cancelAfterBytes(64, cancelOpen)
	_, err := NewStandardSource(InputOpenerFunc(func(context.Context, string) (Input, error) {
		return openInput, nil
	})).Open(openCtx, "cancel.rar")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RAR scan cancellation error=%v", err)
	}
	openInput.mu.Lock()
	closedAfterCancel := openInput.closed
	openInput.mu.Unlock()
	if !closedAfterCancel {
		t.Fatal("RAR input was not closed after cancelled indexing")
	}

	data := decodeBase64(t, rar5SolidFixture)
	for name, broken := range map[string][]byte{
		"truncated": data[:len(data)-17],
		"header":    append([]byte(nil), data...),
	} {
		if name == "header" {
			broken[12] ^= 0x80
		}
		session, err := openStandardBytesError(broken)
		if session != nil {
			_ = session.Close()
		}
		if !errors.Is(err, ErrCorruptArchive) {
			t.Fatalf("%s error=%v", name, err)
		}
	}

	input := &fakeInput{data: slices.Clone(data)}
	backend, err := (RARDriver{MaxEntries: 2}).Open(context.Background(), input)
	if backend != nil {
		_ = backend.Close()
	}
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("entry limit error=%v", err)
	}
	dictionaryInput := &fakeInput{data: slices.Clone(data)}
	backend, err = (RARDriver{MaxDictionarySize: 256 << 10}).Open(context.Background(), dictionaryInput)
	if backend != nil {
		_ = backend.Close()
	}
	if !errors.Is(err, ErrLimitExceeded) {
		t.Fatalf("dictionary limit error=%v", err)
	}

	session := openStandardBytes(t, data)
	defer session.Close()
	ctx, cancel := context.WithCancel(context.Background())
	destination := newFakeDestination()
	destination.cancelOnWrite, destination.cancel = true, cancel
	_, err = NewDefaultExtractor().Extract(ctx, session, destination, nil)
	if !errors.Is(err, context.Canceled) || destination.active != 0 || len(destination.files) != 0 {
		t.Fatalf("cancel error=%v active=%d files=%v", err, destination.active, destination.files)
	}

	for name, header := range map[string]*rardecode.FileHeader{
		"fifo":   {Name: "fifo", HostOS: rardecode.HostOSUnix, Attributes: 0x1000},
		"socket": {Name: "socket", HostOS: rardecode.HostOSUnix, Attributes: 0xc000},
		"block":  {Name: "block", HostOS: rardecode.HostOSUnix, Attributes: 0x6000},
	} {
		if kind := rarEntryKind(header); kind != EntrySpecial {
			t.Errorf("%s kind=%s", name, kind)
		}
	}
}

func TestSevenZipAndRARFileSessionsDoNotLeakDescriptors(t *testing.T) {
	before, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("descriptor inspection unavailable: %v", err)
	}
	for name, test := range map[string]struct {
		fixture string
		entry   string
	}{
		"7z":  {fixture: sevenZipSolidFixture, entry: "/nested/first.bin"},
		"rar": {fixture: rar5SolidFixture, entry: "/test4.bin"},
	} {
		path := filepath.Join(t.TempDir(), "archive."+name)
		if err := os.WriteFile(path, decodeBase64(t, test.fixture), 0o600); err != nil {
			t.Fatal(err)
		}
		for attempt := 0; attempt < 25; attempt++ {
			session, err := NewStandardSource(FileInputOpener{}).Open(context.Background(), path)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := session.Open(context.Background(), test.entry)
			if err != nil {
				t.Fatal(err)
			}
			var first [1]byte
			_, _ = stream.Read(first[:])
			if err := stream.Close(); err != nil {
				t.Fatal(err)
			}
			if err := session.Close(); err != nil {
				t.Fatal(err)
			}
		}
	}
	runtime.GC()
	after, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	if len(after) > len(before)+2 {
		t.Fatalf("file descriptors grew from %d to %d", len(before), len(after))
	}
}

func TestSevenZipAndRARRegistrationProbeAndClose(t *testing.T) {
	registry := NewRegistry()
	if err := RegisterSevenZip(registry); err != nil {
		t.Fatal(err)
	}
	if err := RegisterSevenZip(registry); !errors.Is(err, ErrFormatRegistered) {
		t.Fatalf("duplicate 7z error=%v", err)
	}
	if err := RegisterRAR(registry); err != nil {
		t.Fatal(err)
	}
	if err := RegisterRAR(registry); !errors.Is(err, ErrFormatRegistered) {
		t.Fatalf("duplicate RAR error=%v", err)
	}

	for name, fixture := range map[string]string{"7z": sevenZipSolidFixture, "rar": rar5SolidFixture} {
		input := &fakeInput{data: decodeBase64(t, fixture)}
		session, err := NewStandardSource(InputOpenerFunc(func(context.Context, string) (Input, error) {
			return input, nil
		})).Open(context.Background(), name)
		if err != nil {
			t.Fatal(err)
		}
		if err := session.Close(); err != nil || input.closeCount() != 1 {
			t.Fatalf("%s close=%v count=%d", name, err, input.closeCount())
		}
		if err := session.Close(); err != nil || input.closeCount() != 1 {
			t.Fatalf("%s repeated close=%v count=%d", name, err, input.closeCount())
		}
	}
}

func openStandardBytes(t *testing.T, data []byte) ArchiveSession {
	t.Helper()
	session, err := openStandardBytesError(data)
	if err != nil {
		t.Fatal(err)
	}
	return session
}

func openStandardBytesError(data []byte) (ArchiveSession, error) {
	input := &fakeInput{data: slices.Clone(data)}
	return NewStandardSource(InputOpenerFunc(func(context.Context, string) (Input, error) {
		return input, nil
	})).Open(context.Background(), "archive")
}

func mustSHA256(t *testing.T, encoded string) [32]byte {
	t.Helper()
	var result [32]byte
	decoded, err := hex.DecodeString(encoded)
	if err != nil || len(decoded) != len(result) {
		t.Fatalf("invalid SHA-256 %q: bytes=%d error=%v", encoded, len(decoded), err)
	}
	copy(result[:], decoded)
	return result
}

const (
	sevenZipSolidFixture         = "N3q8ryccAARGUuWLEwEAAAAAAAAiAAAAAAAAADPx89TgAHgAQl0AMxpKrAxyv5zanmNHqsOoM8h3iPz4CdGG4jgxs+gyFCxw82pv7XMvwMkBjmHWBjXQTP6SNG6GxrNd8g3HMi399AAAAAAAgTMHrg/SdAR9QMCQ0v99aU2N1IsYALrqiEqu2Ii2u9hhAVjshDedlivYQpY+t0//6+Fc3Ely0KLelI013mQUq7r2RxJT3TChjkNM2llgROz57cCAkjb6xeuczlB5m1gdkU5VG12/Fj1pOwihZFn1/SMU/NlKQSRmSqLVt9XCj9/D+Dqbjpa697YxA1GILlBTPSsb2SlFCtfb/x+bWqj6gZ8cWEU4DjlEHbaBSzyf+BeF9VeLTDr3jdJdNo9OiUG5FcoaKugAABcGSgEJgMkABwsBAAEjAwEBBV0AEAAADIFuCgErqjZzAAA="
	sevenZipLargeFixture         = "N3q8ryccAAQvuI3WfgEAAAAAAABqAAAAAAAAAIYgo9b/95oBa10AAG/9//+jt/9HPkgVcjlhUbiSKOajhgf57uQegtMvxTo8AUuxfsmKik0vow3Zf6bjjCMRU+BZGMV1iuJ3+LaUfwxqwN50SWTi6VxTsgTY90QMq18NbUbp5cN2iLeWV6y2TeFpHW/7S4gQbELLiD9cAI/QTq8mKJRxHz2PJOFwnqcjX+woy4XRlZiKfiqR8id19xnABphNmP3Yr9WQD8QlU/j1kTYxBaWw7m/BcE1HDNGREaqtYB26zrEnGFxZhulmUli+6XasWeTlWwUI+cfarfz7Uit0zR5bIEL53VM9+ClkCTuAyyps37U78MS9Ll+qDz5LZkKQEw7/EJP4cXhZ+AvN/5UoRg+p/Hze+5owLlbAj4Xzg4HAZcQlU/j1kTYxBaWw7m/BcE1HDNGREaqtYB26zrEnGFxZhulmUli+6XasWeTlWwUI+cfarfz7Uit0zR5bIEL53VM9+ClkCTuAyyps37U78MS5K+qXgAhkAAUAvdcUYQAAAQQGAAEJgX4ABwsBAAEhIQESDOAAACAACAoBfoeJjQAABQEZCAAAAAAAAAAAESUAaQBzAHMAdQBlADMANQAtAGwAYQByAGcAZQAuAGIAaQBuAAAAFAoBAMpKP2Owft0BFQYBACCAtIEAAA=="
	sevenZipEncryptedFixture     = "N3q8ryccAATwvrwIkAAAAAAAAAAuAAAAAAAAAJqfOXSnyab1eKFDeg8ShHwVkCBoC0J1a/JG4qNDVmXWe000IbIoBauUq/oV69imXbzBr6cD5+JplQTetvqH0TTXNBcJwO6D051yKAYxdnmV9/2mHZnD8M8zAxqrqQlwR9hCN8Km/bjkdfKYaTOyMZy7Gr54XQjOufVofzzkklwiVAMCTYL4lwIxjpQrcSVmhiSJU60XBiABCXAABwsBAAEkBvEHARJTDw2CxfMiZgFUm1LiJQvCFdUMagoBo/GnegAA"
	sevenZipDataEncryptedFixture = "N3q8ryccAARndclpIAAAAAAAAABqAAAAAAAAABjfgdxxhAfXAM/flPuLT/WC7NHlH10M7xhPSPtSfNyFonpNqwEEBgABCSAABwsBAAIkBvEHARJTD9+CmPxb6N8eM6J//OZ4G34hIQEAAQAMHioACAoBP0fzYgAABQEZAQARFQBmAGkAcgBzAHQALgBiAGkAbgAAABQKAQCeLdg6sH7dARUGAQAggLSBAAA="
	sevenZipManyFixture          = "N3q8ryccAATnZBqh3goAAAAAAAAjAAAAAAAAAKd/63nmP/8IuV0AAGp+9wmLzB622Yyc5W/GZhjsjHxPbnQy3jvIR5RyglV5rnXkEWEWrZowWed4ugl6AGqBJIphgVuhUFF7H+JlCDzRl/CtSQUfNeN3GnmhO/V5y8L0PheTAHeeMw4SqtlIiBh7A4LzWnx0nAb/twG8li0dVX0YkTBT+oT7v3FXKkCZVCmIPS77LJWIu6xKS5nSPdhQbL0M0r8/TU8NLagZy9Dai0Yi0anqo+j+Cu1WfR3X92qIE2eTHGZOF5JjctG9iFQK3oyc5wlvWjnTxbPS8xkId97Uknf5f0lakKeQi8kvE7UcPqFYOrgmtgwsnxYDCZZk9nJmOKLgOVa9UYYPBXB/7zlAcfQpBPI8YdRDUTT9w6fY+jXfAFXVDJC5OwBXWfsunFe890UYYcKwG8l7AAnfEtUku8EmqijruHRff3edCSGyF2uZj75AURKzwc4zTZ4bqUP6Az0VQA98Ok7bdEa5XhsQEf2X/xkbDPYnZu6gVZsJpQ+bmr7DSP0PzY9F+z1S+FZ28j8v4QI8HviB4sAlongK0nMrgsKs7A/DtocXWfa9q7ilGBuV6Hv0YbwIRTYGU5bF0HIBhbBU0DBwcbMNhxhtTLU0bD7qCJ+FidAe5XWMpdvqVQQNMlLFqh4T2SKCbBy7qOAeQer1ibtIrNsywN2kmqOj7dnxdnl8YOKVvtgSLu8dH8EG7soisbwOejFVrwc6aXXq0w2Npz6QnMNzfLoHT7oSZiGPfpOsV+jge1XPi7Qmi4crd5KIXzmeXJ45of5vlWIHEsnQvNbiLHt4hWSloBp+rjvl+S9HsEH2vwN3RVkCJLVh/FmUHSLZZKl+4MWuxcpA4HzT/W9j4Ix2ZRrcj5HEERTpVGkMg4mPIGNaEj4AQCI" +
		"EFlYlX169AJLQ9rj07Re4WfBgf+TUMdCamQi83nJ7WtX9QOZtm5X7xWKM9Bw7PZCgpOuFNcH2RCg8in5xRhEwwPJdjtzrC0Nr68yNw2V6m8zYbB3ZXJ0ntTxG8sLL+5nCOCptJMOV8CKOnmO7ZRjmDR+85vjvU9YgTVvq4B5vy09dB6Yp4ZOIpM3WL3XXSxK7nZprbZp1Wo/K9ibBOAAHqzj8fZpMlxN1Ii85Rjc2XOb2bxy2NXVKn+J9t2oQjFcWSnWFbsnYb8kv+mzKFWUH9u6WTZm7HWkwh2YVLpi536gaZRgTBmXxe8bLZjd10V8k5ZtLLpB2Q3uuDnKHNUPNSnBeQj2N5I8GNq/tzKGaIetXHr4v4rSYAvRbMEG+EGR5nWXdDoTusjnVrt++zu3cy60xk+JeWcgG+nZg4FwZlRvRq+ELkQfcJ40mr5DXHNm92Kh+EcBbBLsmAMy0YG5VTgrrAPIUTrLnIZ+hM8RfJdz+xGR58pnyUhKrwIQq+Fq/I35JH6AUD5p8P+nrHFJZoq352PsdWi2g4OoLBTizl537HHcuBRcLkoKF85WHsK1pKQ0OJow26fuqiF7Q9eP2rSNXaOt2TgKN6vq7dwf/Og7C5klPEv3PeMiVn6DW09pUhtuWp3eNMqvSlfv+FJXp3smu1v0nARkHiwxa2iFecltQx1EqL5k+SVlYU9TxKr0ZKUpP0xUKSfgZ/8ypLrEU2DhFxevh0SsGs6O+0YmvBpwXdOMRfroAzUcx6aHZlBPvWCmxuXPuDZm8FIx88bHQj1Aq3mhCTLZILydvYY7om9WjZpY42HHEOgW6MmLiRkGNDm7BDMwwIRprztIKTsCr+Mt68FYaHDQGv54xEn3z+YwwZnxFKpoBlPR6t4CKls4fgtIJ38p1p9djnMvv32DNzhvLyzgeWDzew9PlPBPPm+LzaAZTVWko1uYCbFlWf657OOYpA1+lBu19Y3qGd/AYxD3uxHqcovdcIVHbaRQBOiBFEfYCuYnhv3R3cUddp4utmJwbHYzK8GkDwtgMBNzZSuM3rSkwsFgVGlN0+DUByjvcDqBraJLL2VZJk0NsOlGfS94uoQ4C80CF2mTRnD7+IVBm/mOEXlTA31pisFofouo9zf2MHuaNYLVM5hOK9BVs/8vH/f9+oZpUEZt5rLFD8tls3DNmRc6elXQkI9//HRx/RLyEnb1vyEwYU/ejjSbKS/bv4NLMZZ84gxeQ1Vl+atGdNbEo9OrdSPQNbflzW1hUJYUfya2aF3pA9cBIcfbEI/KuVlV06Stz/bHMa3/zmMKB+TeI9h4dfMUKZhkH1Ko/5Oa/Y0zOd5IhbS42KJy2hqRNYNDWPgmAsVAiqlMcOOnFixXEJjGUxGP6q2fL03tKoMErU8g5IKmoc7lrvekx4oEx1PsH0AQHzvH+UfYCzbenlNFq5nx9ogPyQdb4+Grot7YQwgiGhmXm1xGw7bLZC9OyCyXWLtR8+NEObW7/8vn9DKm3OMKDUv7Of/N67tJQNE+8rzvCstS+fgLCwDBfg27y5ARvxhcioVwR2NcgIhLrheAjfFn58MhUQk1KJp/ebsVc1YeStgzGDAbtrZOng4ZEf6lrQX6yOXk+/rZOO/yRC/Q2vouMvb3cBpiAgytgaha/rLvwSaKfPV0QIroS1XRT+gvTBoQ+VcgLcLTcs2fcCQsHdoLeAmUh71Z+KZ+OKotv4gzdaK3ugwUY7ubY+/uZAwu8lH14URtNXin57Avc8CoTmO8hFx1ur4+aOSNF15yb/cdSje0MiUCfaHl71I/hD22z8x5uMQAeHDrTq+1QybJHS4ktAkX9dr6gyqWTK6zqAsTI+jCzKH6qB9adXSZr38ycSCEcjrt0IerWMyz4WdsfD9t4Ud7cHHmdE4ql/GyL1TntaNo6vDHS+HsFfaqG148LVYmXYY0N98ev0ca0gv8KNwvQD5bm1oizbJQCifjrtEZw5VN+elSYG4XotkAAylHXZspTmsTHWhjyGqtLQ5ifp5YJhAJS5UqiNHj2GmI9ifVvEfpO51LikgZWGZ5EnuLS5Eb2VPCIdSww28JQVJEilwYDX8f+6DDAAAAAAIEzB64P1YkcLVck0/6zcBaxcUrPgHxbEO2LW+WB4rGdGiWiB044sS2KMkkWAO1r2xE2ppskezev+mqumn4blPsmvvUSLpZuZC+yHN1l8dN752p7WICGg497oNOJgZ10o9Eg4YwL75hDkc4khb2yNMqIu530nptBnH8L3FTIzVc+2pxwMFNs02vTgBb+o3/Dr7WPYK51AYBqkrSKb9Oahnmy7o1dp5WPIKJL4BZQjDQV9PLR8yXgP3ugnu9Y4KycUyqmPXb3svzy/QGhrKQNF6qrdBzgi21xKSBAQaPJCkblIMawsqXSLUHBHoRkjioYS59p4IKyzG7mjgiM/hcMhstjGuBue/pREOm7FjloVytWMX+sxAIW79ERAsGz9pNzgx/N+foIHPJOYdP2Ek1PB85sxHRS0ZeoGUsjT7wPyZRQeCqDFLTJhUQ33Bdq8Lmtc9JB2MSlcX+tSDzy51ChYkDMZlGf57K6r26zqOa1oW8SfwNnhJTlri5JX3ubsOkU3mUD+FhVhOybOsX7Wi6uEpF9+f/HgPH7t991iLiUVhUNfDYrmaeCdsnqf0SsRsa72uOsAt43Q3VOTIyvautND+E1zfH4rqoy11WAf0RhpwZV8dvkAE+TmTGIDMYhfkFkVQADkvjBq8WPWuGZgcSJWD9Bn9cwDHzW+tUrO4SHUUFJ3jQQG4j2HIPSCyPvlh/AEGosLFtKGjVg4AAAFwaIwQEJgh0ABwsBAAEjAwEBBV0AGAAADJCiCgFGGy1iAAA="
	sevenZipUnsupportedFixture = "N3q8ryccAAQHT5vyIAAAAAAAAABaAAAAAAAAAIeHACd9x8EJAAAEBdC7Kaz2S0opwsX2NvBuT616OLEeEH5GBwEEBgABCSAABwsBAAEDBAEJDCoACAoBP0fzYgAABQEZDAAAAAAAAAAAAAAAABEVAGYAaQByAHMAdAAuAGIAaQBuAAAAFAoBAJ4t2Dqwft0BFQYBACCAtIEAAA=="
	rar4Fixture                = "UmFyIRoHAM+QcwAADQAAAAAAAABj0nQgkCUABgAAAAYAAAADzyoc5QJ/dkkdMAMAgIEAAHJhcgDAdW5hcnIKxD17AEAHAA=="
	rar5SolidFixture           = "UmFyIRoHAQAJ78hvCwEFBwQGAQGAgIAAGYyU/ycCAwv5AgSAIKSDAsayE36AHQEJdGVzdDEuYmluCgMTZ1+sWxpanhDJ53UBGGVUZSb0gFf18+fPkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkkv885nDWtl1e+1F08qTnVyzt8e57rfRrMzrw8/HdNt72b6d/xjNZ55rDOrM6c/B3AAIAIAbDDfz8e/u7ezr6uno5+bl5OPi4eDf3t3c29rZ2NfW1dTT0tHQz87NzMvKycjHxsXEw8LBwL++vby7urm4t7a1tLOysbCvrq2sq6qpqKempaSjoqGgn56dnJuamZiXlpWUk5KRkI+OjYyLiomIh4aFhIOCgYB/fn18e3p5eP//v7/P372Y9gpnCmWvV8oojX8kIW1wFtxYDE0aLZQlkTKA5tgxgxNmyIiWkIW1wF+YsBiaNFsoSyJlAc/IMYMTbyRES0hC2uAvxFgMTRotlCWRMoDn4BjBibeCIiWkIW1wF94sBiaNFsoSyJlAaYdeFfmOuV99xavpt6r5i+pz15Tl7inI2visX+ADtz4pEnAgMLmQAEgCCkgwLLr2bxwB0BCXRlc3QyLmJpbgoDE3pfrFstVHMXQQ0WcAAgAgBqX8f3ueDF6n8w68O/j+X+AJaUzIcnAgMLqgAEgCCkgwLZI7GfwB0BCXRlc3QzLmJpbgoDE35frFvQPQADQD0ncAAgAgBt1/H98w/vTQ8rKB9IY7gh9IY7gh9IY7gh7mHXh38fy/wAjXhTbCcCAwuZAASAIKSDAtQ+xBDAHQEJdGVzdDQuYmluCgMTgV+sW6EmHRJCDhZwACACAG2X8f3s8GL2P5h14d/H8v8AHXdWUQMFBAA="
	rar5UnicodeFixture         = "UmFyIRoHAQDz4YLrCwEFBwAGAQGAgIAAPP0yECgCAwuNAASNACDmxubrgAAADPCfkYvwn4yOLnR4dAoDAkaJeFby69kBSGVsbG8sIHdvcmxkISPZiwhIAgMcAAQNIAAAAACAAAAd4pK94pOQ4pOh4pOTIOKTgeKTmOKTneKTmi50eHQKAwJGiXhW8uvZARAFBAAM8J+Ri/CfjI4udHh0kNHOR2ECAxwABACgCAAAAACAAAA18J2SrvCdk47wnZOC8J2St/CdkZzwnZOB8J2SvvCdkrgg8J2Qv/Cdkr7wnZOD8J2TgC50eHQKAwIeXHqeBOzZARAFAgAM8J+Ri/CfjI4udHh0HXdWUQMFBAA="
	rar5LinksFixture           = "UmFyIRoHAQAzkrXlCgEFBgAFAQGAgACEvYyuHgIChQAGhQCkgwI4jbdcIReTfYBAAQhmaWxlLnR4dDEyMzQKYxpTOS0CAw0ABgjtwwJXjbdcAAAAAIBAAQtzeW1saW5rLnR4dAwFAQAIZmlsZS50eHSOuvx1JAIDCAAGA+3DAkmWt1wAAAAAgEABB2RpcmxpbmsHBQEBA2RpcqP/f8YXAgIABwDtgwFGlrdcAAAAAIAAAQNkaXIdd1ZRAwUEAA=="
	rar5HardlinkFixture        = "UmFyIRoHAQAzkrXlCgEFBgAFAQGAgABrpMR4HgIChQAGhQCkgwI4jbdcIReTfYAAAQhmaWxlLnR4dDEyMzQK7YgC0S4CAw0ABgWkgwI4jbdcAAAAAIAAAQxoYXJkbGluay50eHQMBQQACGZpbGUudHh0HXdWUQMFBAA="
	rar5EncryptedFixture       = "UmFyIRoHAQCuI9KQIQQAAAEPaAuw0KfIvaHedKdxMjSbGbcKghg7J7kA48ppJRDshMehHkYtfQ41TsTW1krt6Tl3x7oj46TcFBvKdO5M3PzcxjhfvPaKM+6VdtWzTK5WbLTVjAZAKU39cHaXSmTHGareMmi1q2J0+Rt3M4QJjUwX3IACEDNux82FP6G5qdUhXD3hLZOVH//RjmJUmafz277uR1+RWwOL0xV4OHCguxCdWrT6eabORj2lcFFtRNvxTsQm67rpS0z3AOSzmSQc60PMdPI3rULZC8LqGEHJ/T2Mm3Ffd+7tpOW7qhPeQ2V30iTNxp2cTxHfLL4EQ9f42IflyMXRjh4iusRr0VhKYKGL0gW9h/JKrh9F2TzMQibzIs3R2OhoO1W1Qu8NFBgqZxNmqF+HvJIqyVLSzEVqvP4hT3Utzq7ySXFw/UEnh3z3BzzIUph/NJ6a7af2VkBmg0nnZsQBR0m7ahocZnQO7HFXN8aeCGIY5D6DWSb1OaMTLdcElWzYjQSp7Pcv6eneNTwR5cHq3/mqP92qNxXphWUcfAbn03co9gd5zQJzK8fzr4xEoO5Bc6rA7R7f6I8I/89e1a/0rPlottbw3qfTA5ZzWGFWsg0QN1cGUl7L/me6FLrm3HG3eAMOd9Dzpbh75hJbutWAVrQRq9gp0WvY3DB9OhEF/Vt8l9zQGckAC0MaoXeO0vwijsZEjCn1Sc3Jx8ZhiqsoVXcEDbGFc+uDNu7VrlfAVWM3zoncn1UBBOLg61LVu8bq7XqNKKyD28RZcpbv7pFfNQQS1MYyEO+tPwY39fSWuL2iVN8iDXbz2b/sDFUwxTWwi00menGYlJJgOoQRxagRx+O525pnIfDSazWQUk8Hj31OBaNlAdbU2mzLr1ssqcSngnENtmV2XS055B91I1iUXTvfA1Hd3HDk8UhFzN/mfPg9zJt1eO72RA=="
	rar5MultiVolumeFixture     = "UmFyIRoHAQBt4SgnCwEFBwEGAQGAgIAAEP5UsygCEwvhhgAEv8UApIMC4JlDmoADAQh0ZXN0LnR4dAoDEyO9GGi6v4cPz7QlBEVUMzUFU/JQNHL7mGuFIr5z/J6B4bcvXfL11LjidU6p04HF6D3xMapGjQBCKOxFtYcNiyPkggDd6gOAjCMD/5QACQANA/frHrT1r6z629b+uPXPrr1jyJ3Fx3Gx3Hx3Ix3Jx3Kxx+bmdzdJp5RtpNJpNJpNJpNZrNfPaW1ms1ms1mszMzMz5yLZmZmZmZtNptNpt588ttNptNpvN5vN5vN/PrbbzebzicTicTicTjzpluJxOZzOZzOZzOZz52u3M6nU6nU6nU6nU6nXgL7BnvsG++w899hHvsKe+wn32HvvsK++wt782/0bXeDjwc+D94OvB/8Hfg87Hvc7zb6TSaTSaTSaTSaTWazWazWazWazWazMzMzMzMzMzMzM2m02m02m36/jzH6fj57+I+n9jaf8f2/p5j+//juvx83/+x/K7g/r/v7r/pp/T/jDv+/PW/fbg+Ly9rzeMC+MDeMD+MEeME+MHvGCvGD/jBf1gz6wb4w8+sI+sKfWE/WHv1hX6wt9YX+sMeMM97r7QxMTExMTExMTE0mk0mk0mk0mk0mk1ms1ms1ms1ms1mszMzMzMzMzMzMzNptNptNptNptNptN5vN5vN5vN5vN5vOJxOJxOJxOJxOJxOZzOZzOZzOZzOZzOp1Op1Op1Op1Op5fOJiYmJiYmJiYn+vwF13j7QxMTExMTExMTy+cTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTExMTE7yBBiIECBAgQIECBAgQIECBAgQIFdp8Wutda611rrXWutdYECBAgRpBGk0mk0mk0hpECBAgQIECBAgQIECBAgQIECBAgQIECBAgQIECBAgV2vxa611rrXWutda611gRiCBAg1iBAgQI1msFbzLPx9oazWazWeXygQIECBAgQIECBAgQIECBAgQIECBAgQIECBXZ+LXWutda611rrXWusCBAgQIECBAgQIECBAjMzMwRmZmZmGYgQIECBAgQIECBAgQIECBAgQIECBArtvi11rrXWutda611rrAgRiCBBtECBAgQIECBAgQIECBG02m02m0NvL52m07y+0BAgQIECBAgQIECBAgQIECBArt/i11rrXWutda611rrAgQIECBAgQIECBAgQIECBAgQIECBAgQIItHUSYDBQQBAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="
	rarNestedFixture           = "UmFyIRoHAM+QcwAADQAAAAAAAACWn3QgkEMAEAAAABAAAAAC8RLWl2xhEj8UMBAAIAAAAHRlc3RkaXJcdGVzdC50eHTwv1PhC3VhEj/Dmn91YRI/w5p/dGVzdCB0ZXh0IGZpbGUNCkOCdCCQOwAQAAAAEAAAAALxEtaXbGESPxQwCAAgAAAAdGVzdC50eHSwv1PhC2NhEj/jnQZsYRI/U+ELdGVzdCB0ZXh0IGZpbGUNCo7NdCCQQwC5AQAAuQEAAAI311xbx2ESPxQwEAAgAAAAdGVzdHNob3J0Y3V0Lmxua/D/43kXuGESP7MCBF1MFz+yiYlMAAAAARQCAAAAAADAAAAAAAAARpsAAAAgAAAAY72qb8FdzAHTPjqDwV3MAVP/0XnBXcwBEAAAAAAAAAABAAAAAAAAAAAAAAAAAAAAQgBAADIAEAAAABI/bYEgAHRlc3QudHh0AAAoAAMABADvvhI/ZIESP22BFAAAAHQAZQBzAHQALgB0AHgAdAAAABgAAABfAAAAHAAAAAEAAAAcAAAALQAAAAAAAABeAAAAEQAAAAMAAABbsOEkEAAAAABDOlxEb2N1bWVudHMgYW5kIFNldHRpbmdzXG93bmVyXERlc2t0b3BcdGVzdC50eHQAAAoALgBcAHQAZQBzAHQALgB0AHgAdAAnAEMAOgBcAEQAbwBjAHUAbQBlAG4AdABzACAAYQBuAGQAIABTAGUAdAB0AGkAbgBnAHMAXABvAHcAbgBlAHIAXABEAGUAcwBrAHQAbwBwAGAAAAADAACgWAAAAAAAAAB3aW54cC1kZXYAAAAAAAAA/B5Q+DAd5E277Sy5lcJZObTdVqGzyeARntQIACcOGcX8HlD4MB3kTbvtLLmVwlk5tN1WobPJ4BGe1AgAJw4ZxQAAAADFAXTgkDoAAAAAAAAAAAACAAAAAHVhEj8UMAcAEAAAAHRlc3RkaXLw/8Oaf3FhEj+TUXyBThc/WEEWKqx04JA/AAAAAAAAAAAAAgAAAAB5YRI/FDAMABAAAAB0ZXN0ZW1wdHlkaXKw/wPNYnlhEj8DzWKmThc/rRcyxD17AEAHAA=="
)
