# PRIDE Checksum Helper

This folder helps you create the `checksum.txt` file required for a PRIDE submission.

It uses a small program to generate SHA-1 checksums in the format expected by PRIDE. For the official background and requirements, see the [PRIDE checksum documentation](https://www.ebi.ac.uk/pride/markdownpage/checksum).

## What's in this folder?

You only need to use one launcher file:

- **Windows**: `run_checksum.bat`
- **macOS / Linux**: `run_checksum.sh`

These launcher files start the checksum program for you. You do not need to open anything inside `bin/` yourself.

### What is `bin/`?

The `bin/` folder contains the actual checksum program, already built and ready to run.

Think of it like this:

- `run_checksum.bat` or `run_checksum.sh` = the button you press
- the file inside `bin/` = the program that does the work

Because different computers need different versions of the program, this folder includes one copy for each common system:

| Folder | For |
| --- | --- |
| `bin/windows-amd64/` | Windows PCs |
| `bin/darwin-arm64/` | Apple Macs with Apple Silicon (M1, M2, M3, etc.) |
| `bin/darwin-amd64/` | Older Intel Macs |
| `bin/linux-amd64/` | Linux computers |

You do not need to install Go, Python, or anything else. As long as you have the full folder, including `bin/`, the launcher will pick the right program automatically.

## Creating `checksum.txt`

Put all the files you want to submit to PRIDE in one folder.

Important:

- All submission files must be directly inside that folder.
- Subfolders are not supported, except Waters `.raw` folders (see below).
- The helper only processes regular files in the top level of the folder.

### Waters `.raw` folders

Waters instruments save each run as a folder whose name ends in `.raw`. PRIDE only accepts files, so each of these folders must be zipped on its own. See the [PRIDE submission format guidelines](https://github.com/PRIDE-Archive/pride-resources/blob/main/guidelines/pride-submission-formats-guidelines.md).

The helper does this for you:

- Each `sample.raw` folder is zipped into `sample.raw.zip` next to it, with the folder structure kept.
- `checksum.txt` lists the zip. Upload the zip, not the folder.
- The original folder is left untouched.
- Zipping makes a second copy of the data, so check there is enough free space. Large runs take a while.
- If you run the helper again, it reuses a zip that still matches its folder. If the folder has changed since, the helper stops and asks you to delete the old zip.

Other folder-based formats, such as Bruker or Agilent `.d` folders, are not zipped for you. Zip each one yourself before running the helper.

### Windows

1. Drag your data folder onto `run_checksum.bat`.
2. Wait for the script to finish.
3. A file called `checksum.txt` will be created inside your data folder.

No install step is required.

### macOS / Linux

Run:

```bash
cd "/path/to/checksum script"
./run_checksum.sh "/path/to/your/pride/data/folder"
```

No install step is required.

If macOS says the script is not executable, run:

```bash
chmod +x run_checksum.sh
```

## What Happens During a Run

- The helper checks filenames and folder write access before any zipping or hashing starts.
- Any Waters `.raw` folders are zipped first, in parallel when there is more than one, and newly created zips are checksummed as they are written.
- The helper prints progress as it processes each file. When several files run in parallel, progress lines may arrive in completion order, while `checksum.txt` stays sorted.
- On a brief read error (such as a network share hiccup), the helper retries a few times after checking that the file has not changed. If reading still fails, the helper stops with the file path and error.
- On Windows, the helper asks the PC not to sleep while running and turns off console QuickEdit mode so clicking inside the window does not pause progress.
- `checksum.txt` is only written at the end, after every file has been hashed successfully.
- While the run is in progress, a temporary file called `checksum.txt.tmp` may appear.
- If the run fails, any existing `checksum.txt` is left unchanged.

## Filename Requirements

PRIDE rejects filenames with spaces or unsupported special characters.

Use filenames with letters, numbers, underscores, hyphens, and normal file extensions.

Good examples:

```text
sample_01.raw
experiment-02.mzML
results_file.txt
```

Bad examples:

```text
sample 01.raw
experiment@02.mzML
.hidden_file
```

Also avoid:

- Hidden files starting with `.`
- Subfolders inside the data folder, other than Waters `.raw` folders

## Output Format

The generated file follows the tab-separated SHA-1 format described in the [PRIDE checksum documentation](https://www.ebi.ac.uk/pride/markdownpage/checksum):

```text
# SHA-1 Checksum 
file1.txt	aaf4c61ddcc5e8a2dabede0f3b482cd9aea9434d
file2.xml	356a192b7913b04c54574d18c28d46e6395428ab
```

## Troubleshooting

- **Invalid filename**: rename the file to match the requirements above and run again.
- **Unreadable file on a network drive**: check that the mapped drive is still connected, the file is fully copied, and no other program has it open.
- **Missing program file**: make sure you have the full folder, including the `bin/` directory. If files are missing, download the latest copy of this folder, or ask the maintainer to rebuild it.
- **Large files take a long time**: this is normal. Progress is printed while each file is being read.

## What is a SHA-1 checksum?

A SHA-1 checksum is a short fingerprint of a file's contents.

This helper reads each file, calculates that fingerprint, and writes it into `checksum.txt`. If the file changes later, even by a single byte, the fingerprint changes too.

PRIDE uses these fingerprints to check that uploaded files were not corrupted or altered during transfer. It is a file integrity check, not a judgement of whether the data itself is scientifically correct.

For more background, see the [PRIDE checksum documentation](https://www.ebi.ac.uk/pride/markdownpage/checksum).

## For Maintainers

The files in `bin/` are built from the Go source files in this folder.

If you change the program, rebuild the ready-to-run copies with:

```bash
./build_binaries.sh
```

Then commit the updated files in `bin/`.

To develop or test from source:

```bash
go test ./...
go run . "/path/to/test/folder"
```
