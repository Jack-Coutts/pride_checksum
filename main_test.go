package main

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestValidateFileName(t *testing.T) {
	valid := []string{
		"4171_report.txt",
		"4171_Sample2A_S4-A4_1_54910.d.zip",
	}
	for _, name := range valid {
		if err := validateFileName(name); err != nil {
			t.Fatalf("expected %q to be valid: %v", name, err)
		}
	}

	invalid := []string{
		".hidden_file",
		"sample 01.raw",
		"experiment@02.mzML",
	}
	for _, name := range invalid {
		if err := validateFileName(name); err == nil {
			t.Fatalf("expected %q to be invalid", name)
		}
	}
}

func TestRunWritesPrideChecksumFile(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "file2.txt"), "two")
	writeFile(t, filepath.Join(dir, "file1.txt"), "one")

	if err := run([]string{dir}); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Join(dir, checksumFileName))
	if err != nil {
		t.Fatalf("could not read checksum file: %v", err)
	}

	got := string(gotBytes)
	wantLines := []string{
		"# SHA-1 Checksum ",
		"file1.txt\tfe05bcdcdc4928012781a5f1a2a77cbb5398e106",
		"file2.txt\tad782ecdac770fc6eb9a62e44f90873fb97fb26b",
	}
	for _, want := range wantLines {
		if !strings.Contains(got, want) {
			t.Fatalf("checksum file missing %q:\n%s", want, got)
		}
	}
}

func TestCollectFilesRejectsSubfolders(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "subfolder"), 0o755); err != nil {
		t.Fatalf("could not create subfolder: %v", err)
	}

	if _, err := collectFiles(dir); err == nil {
		t.Fatal("expected subfolders to be rejected")
	}
}

func TestRunFailureDoesNotOverwriteExistingChecksum(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, checksumFileName), "previous checksum\n")
	writeFile(t, filepath.Join(dir, "bad name.txt"), "bad")

	if err := run([]string{dir}); err == nil {
		t.Fatal("expected invalid filename to fail")
	}

	gotBytes, err := os.ReadFile(filepath.Join(dir, checksumFileName))
	if err != nil {
		t.Fatalf("could not read checksum file: %v", err)
	}
	if got := string(gotBytes); got != "previous checksum\n" {
		t.Fatalf("existing checksum was overwritten: %q", got)
	}
}

func TestWriteChecksumRejectsExistingChecksumDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, checksumFileName), 0o755); err != nil {
		t.Fatalf("could not create checksum directory: %v", err)
	}

	err := writeChecksumFile(dir, []fileResult{{name: "file1.txt", sum: "abc123"}})
	if err == nil {
		t.Fatal("expected existing checksum directory to fail")
	}
	if _, statErr := os.Stat(filepath.Join(dir, tempFileName)); !os.IsNotExist(statErr) {
		t.Fatalf("temporary checksum file was not cleaned up, stat err: %v", statErr)
	}
}

func TestCheckFolderWritableRejectsReadOnlyAndLeavesNoFiles(t *testing.T) {
	dir := t.TempDir()
	checksumPath := filepath.Join(dir, checksumFileName)
	writeFile(t, checksumPath, "keep me\n")
	writeFile(t, filepath.Join(dir, "sample.txt"), "data")

	if err := checkFolderWritable(dir); err != nil {
		t.Fatalf("expected writable folder to pass: %v", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("write check left extra files behind: %d entries", len(entries))
	}

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		return
	}
	if err := os.Chmod(dir, 0o555); err != nil {
		t.Fatalf("chmod read-only: %v", err)
	}
	defer os.Chmod(dir, 0o755)

	if err := run([]string{dir}); err == nil {
		t.Fatal("expected read-only folder to fail")
	}
	got, err := os.ReadFile(checksumPath)
	if err != nil {
		t.Fatalf("read checksum: %v", err)
	}
	if string(got) != "keep me\n" {
		t.Fatalf("existing checksum changed: %q", got)
	}
}

type failingFile struct {
	*os.File
	failAfter int
	readSoFar int
	failErr   error
}

func (f *failingFile) Read(p []byte) (int, error) {
	if f.readSoFar >= f.failAfter {
		return 0, f.failErr
	}
	limit := f.failAfter - f.readSoFar
	if len(p) > limit {
		p = p[:limit]
	}
	n, err := f.File.Read(p)
	f.readSoFar += n
	return n, err
}

func withFastRetryBackoff(t *testing.T) {
	t.Helper()
	orig := readRetryBackoff
	readRetryBackoff = []time.Duration{0, 0, 0}
	t.Cleanup(func() { readRetryBackoff = orig })
}

func TestResumableFileResumesAfterTransientReadError(t *testing.T) {
	withFastRetryBackoff(t)

	dir := t.TempDir()
	path := filepath.Join(dir, "sample.bin")
	payload := strings.Repeat("0123456789abcdef", 1024)
	writeFile(t, path, payload)

	opens := 0
	retries := 0
	rf, err := openResumableFileWith(context.Background(), path, func() (readSeekStatCloser, error) {
		opens++
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		if opens == 1 {
			return &failingFile{File: f, failAfter: 500, failErr: errors.New("transient smb reset")}, nil
		}
		return f, nil
	}, func(attempt, maxAttempts int) {
		retries++
	})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer rf.Close()

	h := sha1.New()
	if _, err := io.Copy(h, rf); err != nil {
		t.Fatalf("read failed: %v", err)
	}
	want := sha1.Sum([]byte(payload))
	if got := hex.EncodeToString(h.Sum(nil)); got != hex.EncodeToString(want[:]) {
		t.Fatalf("hash mismatch: got %s, want %s", got, hex.EncodeToString(want[:]))
	}
	if retries != 1 {
		t.Fatalf("expected 1 retry, got %d", retries)
	}
}

func TestResumableFileAbortsWhenFileChangesBeforeResume(t *testing.T) {
	withFastRetryBackoff(t)

	cases := []struct {
		name   string
		mutate func(t *testing.T, path string)
	}{
		{
			name: "size changed",
			mutate: func(t *testing.T, path string) {
				writeFile(t, path, strings.Repeat("x", 2000))
			},
		},
		{
			name: "mtime changed with same size",
			mutate: func(t *testing.T, path string) {
				writeFile(t, path, strings.Repeat("y", 1000))
				later := time.Now().Add(2 * time.Minute)
				if err := os.Chtimes(path, later, later); err != nil {
					t.Fatalf("chtimes: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "sample.bin")
			writeFile(t, path, strings.Repeat("a", 1000))

			opens := 0
			rf, err := openResumableFileWith(context.Background(), path, func() (readSeekStatCloser, error) {
				opens++
				if opens == 2 {
					tc.mutate(t, path)
				}
				f, err := os.Open(path)
				if err != nil {
					return nil, err
				}
				if opens == 1 {
					return &failingFile{File: f, failAfter: 200, failErr: errors.New("transient read error")}, nil
				}
				return f, nil
			}, nil)
			if err != nil {
				t.Fatalf("open: %v", err)
			}
			defer rf.Close()

			if _, err := io.Copy(io.Discard, rf); err == nil {
				t.Fatal("expected resume to abort when file changed")
			}
		})
	}
}

func TestRunParallelHashingPreservesOrderAndMatchesOverlappedSHA1(t *testing.T) {
	dir := t.TempDir()
	// Include one file larger than bufferSize so the overlapped reader path is exercised.
	large := bytes.Repeat([]byte("pride-checksum-block-"), (bufferSize/21)+100)
	files := []struct {
		name string
		data []byte
	}{
		{"Zeta.bin", []byte("zeta")},
		{"alpha.bin", large},
		{"Beta.bin", bytes.Repeat([]byte("beta"), 2000)},
		{"gamma.bin", []byte("gamma")},
		{"delta.bin", []byte("")},
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(dir, f.name), f.data, 0o644); err != nil {
			t.Fatalf("write %s: %v", f.name, err)
		}
	}

	if err := run([]string{dir}); err != nil {
		t.Fatalf("run failed: %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Join(dir, checksumFileName))
	if err != nil {
		t.Fatalf("read checksum: %v", err)
	}

	wantOrder := []struct {
		name string
		data []byte
	}{
		{"alpha.bin", large},
		{"Beta.bin", bytes.Repeat([]byte("beta"), 2000)},
		{"delta.bin", []byte("")},
		{"gamma.bin", []byte("gamma")},
		{"Zeta.bin", []byte("zeta")},
	}
	var want strings.Builder
	want.WriteString("# SHA-1 Checksum \n")
	for _, f := range wantOrder {
		sum := sha1.Sum(f.data)
		want.WriteString(f.name + "\t" + hex.EncodeToString(sum[:]) + "\n")
	}
	if string(gotBytes) != want.String() {
		t.Fatalf("checksum.txt mismatch:\ngot:\n%s\nwant:\n%s", gotBytes, want.String())
	}
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()

	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", path, err)
	}
}
