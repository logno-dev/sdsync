# SD Card Import Plan

## Goal

Create a small CLI tool that imports files from an SD card into the SMB share under a date-based folder like `storage/sd/YYYY-MM-DD/`.

## Desired Behavior

* Import the full SD card contents into a new dated folder on the SMB share.
* Import only media files (images/videos), not all file types.
* Place copied files under `YYYY-MM-DD/Images/` and `YYYY-MM-DD/Videos/`.
* If the card is imported again on the same day, only copy newly added files.
* If the card is imported on a later day without being formatted, only copy files that were added since the last import.
* After the import completes, write updated state back to the SD card.
* Support a "set once, run often" workflow: configure variable settings once, then run `sdsync` with no arguments.

## CLI and Config UX

Primary commands:

* `sdsync` (or `sdsync run`): execute import using saved config.
* `sdsync config --dest /Volumes/storage/sd`: save config values from flags.
* `sdsync config --show`: print current effective config.
* `sdsync config --reset`: clear saved config.

Override behavior:

* Any runtime value can be overridden via CLI flags (for one run only), even if set in config.
* Priority order: CLI flags > config file > built-in defaults.

SD card detection behavior:

* On `sdsync` run, try to auto-detect likely SD card mount path.
* If exactly one candidate is found, show it and ask for confirmation before import.
* If multiple candidates are found, prompt user to choose.
* If none are found, require `--source` or a configured source path.
* During copy, show progress like `Transferred 10/152 files`.
* Support non-interactive runs via `--yes` for scripting/automation.

## State Tracking Approach

Use a hidden state file on the SD card, such as:

`/.sdimport/state.json`

This file will track:

* card identifier
* last import time
* list of files already imported
* file metadata such as relative path, size, and modified time

If the state file is missing, treat the card as a fresh import.
If the card is formatted, the state file is naturally removed and the next import starts clean.

## Import Flow

1. User inserts SD card.
2. User runs a CLI command and provides or confirms the card mount path.
3. Tool creates today's destination folder on the SMB share.
4. Tool scans files on the card.
5. Tool filters for media file types (images/videos).
6. Tool compares current media files against `state.json`.
7. Tool copies only new/changed media files into today's `Images` or `Videos` folder.
8. Tool shows transfer progress while copying.
9. Tool updates `state.json` on the SD card.
10. Tool prints a summary of scanned, copied, and skipped files.

## Implementation Notes

* Build as a small Go CLI (single static binary, easy install/distribution).
* Use Go file operations (with timestamp preservation) and keep `rsync` optional for later.
* Ignore junk files like `.DS_Store` and `._*`.
* Keep the first version manual rather than fully automatic.
* Store user config in a local config file (`~/.config/sdsync/config.json`).
* For now, media type detection is extension-based.

## Initial Config Keys

Start with these configurable values:

* `dest` (required): destination root, e.g. `/Volumes/storage/sd`
* `source` (optional): fixed SD card mount path; if omitted, use auto-detect + confirm
* `ignore_patterns` (optional): defaults include `.DS_Store` and `._*`
* `confirm_source` (default true): require confirmation before import
* `dry_run` (default false): scan and report without copying
* `state_path` (default `/.sdimport/state.json` on source media)

Potential additions later:

* `hash_mode` (off/quick/full)
* `log_file`
* `date_folder_format` (default `YYYY-MM-DD`)

## Decision Log

* Language: Go (decided). Chosen for portability, performance on large file scans, and a simple single-binary deployment.
* Config-first UX (decided): user sets variable values via `sdsync config ...`, then runs `sdsync` directly.
* Runtime overrides (decided): all major config values can be overridden via CLI flags.
* Source handling (decided): auto-detect SD card when possible, with a confirmation prompt before import.
* Destination layout (decided): no source-folder mirroring; route files into `Images`, `Videos`, and `Raw` folders under the import date.
* Progress reporting (decided): print live file-transfer progress during copy.
* Automation mode (decided): add `--yes` to auto-confirm prompts while keeping safe behavior for ambiguous source selection.

## Current Build Status

Implemented in root:

* `main.go`: working Go CLI with `run` and `config` commands.
* `go.mod`: Go module scaffold.

Currently implemented behavior:

* `sdsync config --dest ...` saves config.
* `sdsync config --show` prints effective config.
* `sdsync config --reset` removes saved config.
* `sdsync` runs import using config and optional runtime overrides.
* Auto-detects source candidates under `/Volumes` and prompts when needed.
* Tracks imported files in `/.sdimport/state.json` on the source card.
* Copies only new/changed image/video files into `dest/YYYY-MM-DD/Images`, `dest/YYYY-MM-DD/Videos`, and raw files into `dest/YYYY-MM-DD/Raw`.
* Adds `sdsync raw` interactive wizard for RAW batch queueing, staging next batch, and cleanup that deletes RAW files while preserving sidecars.
* Adds sidecar archive/restore behavior and a wizard action to purge archived sidecars by age.
* Shows transfer progress while copying (for example `Transferred 10/152 files`).
* Shows a scan spinner while scanning source files.
* Prints transfer metrics (size, copy time, average speed, total elapsed time).

## Future Improvements

* Add optional file hashing for stronger duplicate detection.
* Add automatic SD card detection.
* Add logging or import history on the server.
* Add media-specific organization rules if needed later.
