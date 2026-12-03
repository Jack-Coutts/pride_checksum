package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	checksumFileName = "checksum.txt"
	tempFileName     = "checksum.txt.tmp"
	bufferSize       = 4 * 1024 * 1024
	smallBufferSize  = 64 * 1024
	// Cap concurrent hash workers to saturate fast storage without thrashing HDDs or SMB shares.
	maxHashWorkers = 4
)

type linePrinter struct {
	mu sync.Mutex
}

func (p *linePrinter) Printf(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Printf(format, args...)
}

func (p *linePrinter) Println(args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fmt.Println(args...)
}

func workerCount(items, limit int) int {
	if items <= 1 {
		return items
	}
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		n = 1
	}
	if n > limit {
		n = limit
	}
	if n > items {
		n = items
	}
	return n
}

type fileResult struct {
	name string
	sum  string
}

type hintedError struct {
	err   error
	hints []string
}

func (e hintedError) Error() string {
	return e.err.Error()
}

func (e hintedError) Unwrap() error {
	return e.err
}

func withHints(err error, hints ...string) error {
	return hintedError{err: err, hints: hints}
}

func main() {
	os.Exit(runMain(os.Args[1:]))
}

func runMain(args []string) int {
	restore := prepareSession()
	defer restore()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	if err := runContext(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "Error:", err)

		var hinted hintedError
		if errors.As(err, &hinted) && len(hinted.hints) > 0 {
			fmt.Fprintln(os.Stderr)
			fmt.Fprintln(os.Stderr, "What to try:")
			for _, hint := range hinted.hints {
				fmt.Fprintln(os.Stderr, "-", hint)
			}
		}
		return 1
	}
	return 0
}

func run(args []string) error {
	return runContext(context.Background(), args)
}

func runContext(ctx context.Context, args []string) error {
	if len(args) != 1 {
		return errors.New("usage: pride-checksum-helper <folder>")
	}

	dataFolder, err := filepath.Abs(args[0])
	if err != nil {
		return withHints(
			fmt.Errorf("could not resolve folder path: %w", err),
			"Check that the dragged path still exists and does not contain malformed characters.",
		)
	}

	info, err := os.Stat(dataFolder)
	if err != nil {
		return withHints(
			fmt.Errorf("could not access folder %q: %w", dataFolder, err),
			"Check that the folder exists and that you have permission to read it.",
			"If this is a mapped network drive, check that the connection is still active.",
		)
	}
	if !info.IsDir() {
		return fmt.Errorf("this does not look like a folder: %s", dataFolder)
	}

	// Check every name and write access before the slow zipping or hashing starts.
	files, err := collectFiles(dataFolder)
	if err != nil {
		return err
	}
	if err := checkFolderWritable(dataFolder); err != nil {
		return err
	}
	out := &linePrinter{}
	zipped, precomputed, err := zipWatersRawFolders(ctx, dataFolder, out)
	if err != nil {
		return err
	}
	if zipped > 0 {
		out.Println()
		if files, err = collectFiles(dataFolder); err != nil {
			return err
		}
	}
	if len(files) == 0 {
		return fmt.Errorf("no submission files found in %s", dataFolder)
	}

	out.Println("Creating PRIDE checksum file for:")
	out.Println(dataFolder)
	out.Println()

	results, err := hashFiles(ctx, files, precomputed, out)
	if err != nil {
		return err
	}

	if err := writeChecksumFile(dataFolder, results); err != nil {
		return err
	}

	out.Println()
	out.Println("Done.")
	out.Println("checksum.txt was saved in:")
	out.Println(dataFolder)
	return nil
}

func checkFolderWritable(dataFolder string) error {
	probe, err := os.CreateTemp(dataFolder, ".pride-checksum-write-test-*")
	if err != nil {
		return withHints(
			fmt.Errorf("cannot write to folder %q: %w", dataFolder, err),
			"Check that you have permission to create files in this folder.",
			"If this is a read-only or shared folder, copy the files to a writable folder first.",
		)
	}

	probePath := probe.Name()
	closeErr := probe.Close()
	removeErr := retryFileOp(func() error {
		err := os.Remove(probePath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	})
	if closeErr != nil {
		return withHints(
			fmt.Errorf("cannot write to folder %q: %w", dataFolder, closeErr),
			"Check that there is enough free space and that the drive is still connected.",
		)
	}
	if removeErr != nil {
		return withHints(
			fmt.Errorf("could not remove write-test file %q: %w", probePath, removeErr),
			"Check that you have permission to delete files in this folder, and delete the test file by hand.",
		)
	}
	return nil
}

type submissionFile struct {
	name string
	path string
	size int64
}

func collectFiles(dataFolder string) ([]submissionFile, error) {
	entries, err := os.ReadDir(dataFolder)
	if err != nil {
		return nil, withHints(
			fmt.Errorf("could not list folder %q: %w", dataFolder, err),
			"Check that you have permission to list the folder.",
			"If this is a mapped network drive, check that the connection is still active.",
		)
	}

	files := make([]submissionFile, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if strings.EqualFold(name, checksumFileName) || strings.EqualFold(name, tempFileName) {
			continue
		}

		if entry.IsDir() && !isWatersRawFolder(name) {
			return nil, fmt.Errorf("PRIDE checksum input must contain files only; found folder %q", name)
		}
		if err := validateFileName(name); err != nil {
			return nil, err
		}
		if entry.IsDir() {
			continue // run zips it, and the zip is the submission file
		}

		fullPath := filepath.Join(dataFolder, name)
		info, err := entry.Info()
		if err != nil {
			return nil, withHints(
				fmt.Errorf("could not inspect %q: %w", fullPath, err),
				"Check that the file still exists and is not locked by another program.",
			)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("PRIDE checksum input must contain regular files only; found %q", name)
		}

		files = append(files, submissionFile{name: name, path: fullPath, size: info.Size()})
	}

	sort.Slice(files, func(i, j int) bool {
		return strings.ToLower(files[i].name) < strings.ToLower(files[j].name)
	})

	return files, nil
}

func validateFileName(name string) error {
	if name == "" {
		return errors.New("found a file with an empty name")
	}
	if strings.HasPrefix(name, ".") {
		return fmt.Errorf("invalid filename %q: hidden files are not allowed", name)
	}

	for _, r := range name {
		if r >= 'a' && r <= 'z' {
			continue
		}
		if r >= 'A' && r <= 'Z' {
			continue
		}
		if r >= '0' && r <= '9' {
			continue
		}
		if r == '_' || r == '-' || r == '.' {
			continue
		}
		return fmt.Errorf("invalid filename %q: character %q is not allowed; use only letters, numbers, underscores, hyphens, and dots", name, r)
	}

	return nil
}

func hashFiles(ctx context.Context, files []submissionFile, precomputed map[string]precomputedHash, out *linePrinter) ([]fileResult, error) {
	results := make([]fileResult, len(files))
	type hashJob struct {
		index int
		file  submissionFile
	}
	var jobs []hashJob
	for i, file := range files {
		if pre, ok := precomputed[file.name]; ok && pre.size == file.size {
			results[i] = fileResult{name: file.name, sum: pre.sum}
			out.Printf("[ %d / %d ] Generated checksum for: %s -> %s\n", i+1, len(files), file.name, pre.sum)
			continue
		}
		jobs = append(jobs, hashJob{index: i, file: file})
	}
	if len(jobs) == 0 {
		return results, nil
	}

	// Start the largest files first so one huge file does not become a tail after small ones.
	sort.SliceStable(jobs, func(i, j int) bool {
		return jobs[i].file.size > jobs[j].file.size
	})

	workers := workerCount(len(jobs), maxHashWorkers)
	progressInterval := time.Second
	if workers > 1 {
		progressInterval = 2 * time.Second
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobCh := make(chan hashJob)
	var firstErr error
	var errOnce sync.Once
	setErr := func(err error) {
		if err == nil {
			return
		}
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobCh {
				if runCtx.Err() != nil {
					return
				}
				sum, err := hashFile(runCtx, job.index+1, len(files), job.file.path, job.file.name, progressInterval, out)
				if err != nil {
					setErr(err)
					return
				}
				results[job.index] = fileResult{name: job.file.name, sum: sum}
				out.Printf("[ %d / %d ] Generated checksum for: %s -> %s\n", job.index+1, len(files), job.file.name, sum)
			}
		}()
	}

enqueue:
	for _, job := range jobs {
		select {
		case <-runCtx.Done():
			break enqueue
		case jobCh <- job:
		}
	}
	close(jobCh)
	wg.Wait()

	if firstErr != nil {
		return nil, firstErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return results, nil
}

func hashFile(ctx context.Context, index, total int, path, name string, progressInterval time.Duration, out *linePrinter) (string, error) {
	file, err := openResumableFile(ctx, path, func(attempt, maxAttempts int) {
		out.Printf("Read error on %s, retrying (%d/%d)...\n", name, attempt, maxAttempts)
	})
	if err != nil {
		return "", err
	}
	defer file.Close()

	out.Printf("[ %d / %d ] Processing: %s\n", index, total, path)

	size := file.Size()
	return hashReader(ctx, file, path, size, progressInterval, func(readTotal int64) {
		out.Printf("[ %d / %d ] Progress: %s %.1f%%\n", index, total, name, float64(readTotal)*100/float64(size))
	})
}

func hashReader(ctx context.Context, r io.Reader, path string, size int64, progressInterval time.Duration, onProgress func(readTotal int64)) (string, error) {
	if size <= bufferSize {
		return hashReaderDirect(ctx, r, path, size, progressInterval, onProgress)
	}
	return hashReaderOverlapped(ctx, r, path, size, progressInterval, onProgress)
}

func hashReaderDirect(ctx context.Context, r io.Reader, path string, size int64, progressInterval time.Duration, onProgress func(readTotal int64)) (string, error) {
	bufLen := smallBufferSize
	if size > int64(bufLen) {
		bufLen = int(size)
	}
	if bufLen > bufferSize {
		bufLen = bufferSize
	}

	hash := sha1.New()
	buffer := make([]byte, bufLen)
	var readTotal int64
	lastProgress := time.Now()

	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, readErr := r.Read(buffer)
		if n > 0 {
			readTotal += int64(n)
			if _, err := hash.Write(buffer[:n]); err != nil {
				return "", fmt.Errorf("could not hash %q: %w", path, err)
			}
			if size > 0 && time.Since(lastProgress) >= progressInterval {
				onProgress(readTotal)
				lastProgress = time.Now()
			}
		}
		if readErr == nil {
			continue
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		return "", readErr
	}

	return hex.EncodeToString(hash.Sum(nil)), nil
}

type readChunk struct {
	buf []byte
	n   int
	err error
}

// hashReaderOverlapped uses two 4 MiB buffers so disk or network reads overlap with SHA-1 hashing.
func hashReaderOverlapped(ctx context.Context, r io.Reader, path string, size int64, progressInterval time.Duration, onProgress func(readTotal int64)) (string, error) {
	free := make(chan []byte, 2)
	free <- make([]byte, bufferSize)
	free <- make([]byte, bufferSize)
	chunks := make(chan readChunk, 2)
	done := make(chan struct{})

	go func() {
		defer close(chunks)
		for {
			var buf []byte
			select {
			case <-done:
				return
			case <-ctx.Done():
				select {
				case chunks <- readChunk{err: ctx.Err()}:
				case <-done:
				}
				return
			case buf = <-free:
			}

			n, err := r.Read(buf)
			chunks <- readChunk{buf: buf, n: n, err: err}
			if err != nil {
				return
			}
		}
	}()

	hash := sha1.New()
	var readTotal int64
	lastProgress := time.Now()
	var finalErr error

	for chunk := range chunks {
		if chunk.n > 0 {
			readTotal += int64(chunk.n)
			if _, err := hash.Write(chunk.buf[:chunk.n]); err != nil {
				finalErr = fmt.Errorf("could not hash %q: %w", path, err)
				break
			}
			if size > 0 && time.Since(lastProgress) >= progressInterval {
				onProgress(readTotal)
				lastProgress = time.Now()
			}
		}
		if chunk.err != nil {
			if !errors.Is(chunk.err, io.EOF) {
				finalErr = chunk.err
			}
			break
		}
		if err := ctx.Err(); err != nil {
			finalErr = err
			break
		}
		free <- chunk.buf
	}
	close(done)
	// Wait for the reader goroutine to exit before the caller closes the underlying file.
	for range chunks {
	}

	if finalErr != nil {
		return "", finalErr
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func writeChecksumFile(dataFolder string, results []fileResult) error {
	tempPath := filepath.Join(dataFolder, tempFileName)
	finalPath := filepath.Join(dataFolder, checksumFileName)

	file, err := os.Create(tempPath)
	if err != nil {
		return withHints(
			fmt.Errorf("could not create %q: %w", tempPath, err),
			"Check that you have permission to write to the data folder.",
			"Close checksum.txt if it is open in another program.",
		)
	}

	writeErr := writeChecksumContents(file, results)
	closeErr := file.Close()
	if writeErr != nil {
		_ = os.Remove(tempPath)
		return writeErr
	}
	if closeErr != nil {
		_ = os.Remove(tempPath)
		return withHints(
			fmt.Errorf("could not finish writing %q: %w", tempPath, closeErr),
			"Check that there is enough free space and that the network drive is still connected.",
		)
	}

	existingChecksum, existingMode, err := readExistingChecksum(finalPath)
	if err != nil {
		_ = os.Remove(tempPath)
		return err
	}

	if err := retryFileOp(func() error {
		err := os.Remove(finalPath)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}); err != nil {
		_ = os.Remove(tempPath)
		return withHints(
			fmt.Errorf("could not replace existing %q: %w", finalPath, err),
			"Close checksum.txt if it is open in another program.",
			"Check that you have permission to replace files in the data folder.",
		)
	}
	if err := retryFileOp(func() error {
		return os.Rename(tempPath, finalPath)
	}); err != nil {
		_ = os.Remove(tempPath)
		if restoreErr := restoreExistingChecksum(finalPath, existingChecksum, existingMode); restoreErr != nil {
			return withHints(
				fmt.Errorf("could not save %q: %w; also could not restore the previous checksum.txt: %v", finalPath, err, restoreErr),
				"Check that the network drive is still connected and that you have permission to write to the folder.",
			)
		}
		return withHints(
			fmt.Errorf("could not save %q: %w", finalPath, err),
			"The previous checksum.txt was restored.",
			"Check that the network drive is still connected and that you have permission to write to the folder.",
		)
	}

	return nil
}

func readExistingChecksum(path string) ([]byte, os.FileMode, error) {
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, withHints(
			fmt.Errorf("could not inspect existing %q: %w", path, err),
			"Close checksum.txt if it is open in another program.",
		)
	}
	if !info.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("could not replace %q because it is not a regular file", path)
	}

	contents, err := os.ReadFile(path)
	if err != nil {
		return nil, 0, withHints(
			fmt.Errorf("could not read existing %q before replacing it: %w", path, err),
			"Close checksum.txt if it is open in another program.",
		)
	}

	return contents, info.Mode().Perm(), nil
}

func restoreExistingChecksum(path string, contents []byte, mode os.FileMode) error {
	if contents == nil {
		return nil
	}
	if mode == 0 {
		mode = 0o666
	}
	return os.WriteFile(path, contents, mode)
}

func writeChecksumContents(w io.Writer, results []fileResult) error {
	if _, err := fmt.Fprintln(w, "# SHA-1 Checksum "); err != nil {
		return fmt.Errorf("could not write checksum header: %w", err)
	}

	for _, result := range results {
		if _, err := fmt.Fprintf(w, "%s\t%s\n", result.name, result.sum); err != nil {
			return fmt.Errorf("could not write checksum for %q: %w", result.name, err)
		}
	}

	return nil
}
