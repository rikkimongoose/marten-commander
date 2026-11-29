// Package archive defines the format-independent, read-only archive API.
//
// Archive paths form their own POSIX namespace rooted at "/". Drivers expose
// raw entries and file streams; Source validates and indexes those entries,
// including directories implied by nested file paths. The package includes a
// ZIP, TAR, TAR.GZ, 7z and RAR drivers and format-independent safe extraction.
// Plain TAR supports offset-based random access. Sequential and solid formats
// expose an optional one-pass batch stream so Extractor can process many files
// without quadratic rescans. The drivers bound memory and never create an
// unprotected decompressed disk cache.
package archive
