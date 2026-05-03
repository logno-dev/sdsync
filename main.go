package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

const (
	defaultDateFolderFormat = "2006-01-02"
)

var (
	errNoCandidates = errors.New("no SD card source detected")
	imageExtensions = map[string]struct{}{
		".jpg":  {},
		".jpeg": {},
		".png":  {},
		".heic": {},
		".heif": {},
		".gif":  {},
		".tif":  {},
		".tiff": {},
		".bmp":  {},
	}
	rawExtensions = map[string]struct{}{
		".raw": {},
		".cr2": {},
		".cr3": {},
		".nef": {},
		".arw": {},
		".dng": {},
	}
	videoExtensions = map[string]struct{}{
		".mp4":  {},
		".mov":  {},
		".m4v":  {},
		".avi":  {},
		".mkv":  {},
		".mts":  {},
		".m2ts": {},
		".mpg":  {},
		".mpeg": {},
		".wmv":  {},
	}
)

type Config struct {
	Dest           string   `json:"dest"`
	Source         string   `json:"source"`
	IgnorePatterns []string `json:"ignore_patterns"`
	ConfirmSource  bool     `json:"confirm_source"`
	DryRun         bool     `json:"dry_run"`
	StatePath      string   `json:"state_path"`
}

type configDisk struct {
	Dest           *string  `json:"dest"`
	Source         *string  `json:"source"`
	IgnorePatterns []string `json:"ignore_patterns"`
	ConfirmSource  *bool    `json:"confirm_source"`
	DryRun         *bool    `json:"dry_run"`
	StatePath      *string  `json:"state_path"`
}

type State struct {
	CardID         string              `json:"card_id"`
	LastImportTime string              `json:"last_import_time"`
	Files          map[string]FileMeta `json:"files"`
}

type FileMeta struct {
	Size    int64 `json:"size"`
	ModUnix int64 `json:"mod_unix"`
}

type FileEntry struct {
	RelPath string
	AbsPath string
	Info    fs.FileInfo
}

type MediaType int

const (
	mediaUnknown MediaType = iota
	mediaImage
	mediaVideo
	mediaRaw
)

type PendingCopy struct {
	Entry    FileEntry
	Meta     FileMeta
	DestPath string
	Type     MediaType
}

type RawWorkflowState struct {
	Version           int               `json:"version"`
	ArchiveRawDir     string            `json:"archive_raw_dir"`
	WorkDir           string            `json:"work_dir"`
	ActiveBatch       int               `json:"active_batch"`
	BatchFiles        int               `json:"batch_files"`
	BatchBytes        int64             `json:"batch_bytes"`
	SidecarExtensions []string          `json:"sidecar_extensions"`
	CreatedAt         string            `json:"created_at"`
	UpdatedAt         string            `json:"updated_at"`
	Files             []RawWorkflowFile `json:"files"`
}

type RawWorkflowFile struct {
	RelPath string `json:"rel_path"`
	Size    int64  `json:"size"`
	ModUnix int64  `json:"mod_unix"`
	Batch   int    `json:"batch"`
	Status  string `json:"status"`
}

const (
	rawStatusPending = "pending"
	rawStatusStaged  = "staged"
	rawStatusCleaned = "cleaned"
)

type stringSliceFlag struct {
	values []string
}

func (s *stringSliceFlag) String() string {
	return strings.Join(s.values, ",")
}

func (s *stringSliceFlag) Set(v string) error {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	s.values = append(s.values, v)
	return nil
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return runImport(nil)
	}

	switch args[0] {
	case "config":
		return runConfig(args[1:])
	case "run":
		return runImport(args[1:])
	case "raw":
		return runRaw(args[1:])
	case "help", "-h", "--help":
		printRootUsage()
		return nil
	default:
		if strings.HasPrefix(args[0], "-") {
			return runImport(args)
		}
		return fmt.Errorf("unknown command: %s", args[0])
	}
}

func runConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	dest := fs.String("dest", "", "Destination root directory")
	source := fs.String("source", "", "Fixed source mount path")
	statePath := fs.String("state-path", "", "State file path on card")
	show := fs.Bool("show", false, "Show effective config")
	reset := fs.Bool("reset", false, "Reset config to defaults")
	confirmSource := fs.Bool("confirm-source", false, "Prompt before import source")
	dryRun := fs.Bool("dry-run", false, "Run import in dry-run mode")

	var ignores stringSliceFlag
	fs.Var(&ignores, "ignore-pattern", "Ignore pattern (can be repeated)")

	if err := fs.Parse(args); err != nil {
		printConfigUsage()
		return err
	}

	config, configPath, err := loadConfig()
	if err != nil {
		return err
	}

	if *reset {
		if err := os.Remove(configPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("reset config: %w", err)
		}
		fmt.Printf("Config reset: %s\n", configPath)
		return nil
	}

	if *show {
		printConfig(configPath, config)
		return nil
	}

	updated := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "dest":
			config.Dest = strings.TrimSpace(*dest)
			updated = true
		case "source":
			config.Source = strings.TrimSpace(*source)
			updated = true
		case "state-path":
			config.StatePath = strings.TrimSpace(*statePath)
			updated = true
		case "confirm-source":
			config.ConfirmSource = *confirmSource
			updated = true
		case "dry-run":
			config.DryRun = *dryRun
			updated = true
		case "ignore-pattern":
			config.IgnorePatterns = append([]string(nil), ignores.values...)
			updated = true
		}
	})

	if !updated {
		printConfigUsage()
		return nil
	}

	applyConfigDefaults(&config)
	if err := saveConfig(configPath, config); err != nil {
		return err
	}

	fmt.Printf("Config saved: %s\n", configPath)
	printConfig(configPath, config)
	return nil
}

func runImport(args []string) error {
	startTime := time.Now()

	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	dest := fs.String("dest", "", "Destination root directory")
	source := fs.String("source", "", "Source SD card mount path")
	statePath := fs.String("state-path", "", "State file path on card")
	confirmSource := fs.Bool("confirm-source", false, "Prompt before import source")
	dryRun := fs.Bool("dry-run", false, "Run import in dry-run mode")
	yes := fs.Bool("yes", false, "Non-interactive mode; auto-confirm prompts")
	sim := fs.Bool("sim", false, "Simulate a sync with sample files")

	var ignores stringSliceFlag
	fs.Var(&ignores, "ignore-pattern", "Ignore pattern (can be repeated)")

	if err := fs.Parse(args); err != nil {
		printRunUsage()
		return err
	}

	if len(fs.Args()) > 0 {
		return fmt.Errorf("unexpected arguments: %s", strings.Join(fs.Args(), " "))
	}

	config, _, err := loadConfig()
	if err != nil {
		return err
	}

	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "dest":
			config.Dest = strings.TrimSpace(*dest)
		case "source":
			config.Source = strings.TrimSpace(*source)
		case "state-path":
			config.StatePath = strings.TrimSpace(*statePath)
		case "confirm-source":
			config.ConfirmSource = *confirmSource
		case "dry-run":
			config.DryRun = *dryRun
		case "ignore-pattern":
			config.IgnorePatterns = append([]string(nil), ignores.values...)
		}
	})

	applyConfigDefaults(&config)

	if *sim {
		return runSimulation(config.DryRun, startTime)
	}

	if strings.TrimSpace(config.Dest) == "" {
		return errors.New("destination is not set; run 'sdsync config --dest <path>' or pass --dest")
	}

	resolvedSource, err := resolveSource(config, *yes)
	if err != nil {
		return err
	}

	source = &resolvedSource

	if err := ensureDir(config.Dest); err != nil {
		return fmt.Errorf("destination unavailable: %w", err)
	}

	importDate := time.Now().Format(defaultDateFolderFormat)

	stateAbsPath := absoluteStatePath(*source, config.StatePath)
	stateRelPath := strings.TrimPrefix(filepath.Clean(config.StatePath), string(os.PathSeparator))

	state, err := loadState(stateAbsPath)
	if err != nil {
		return err
	}

	stopScan := startSpinner("Scanning source")
	entries, err := scanSource(*source, config.IgnorePatterns, stateRelPath)
	if err != nil {
		stopScan("scan failed")
		return err
	}
	stopScan(fmt.Sprintf("Scanned source (%d files found)", len(entries)))

	newStateFiles := make(map[string]FileMeta, len(entries))

	scannedFiles := 0
	scannedImages := 0
	scannedVideos := 0
	scannedRaw := 0
	nonMediaSkipped := 0
	unchangedSkipped := 0
	copiedImages := 0
	copiedVideos := 0
	copiedRaw := 0

	usedDestPaths := map[string]struct{}{}
	pending := make([]PendingCopy, 0, len(entries))

	for _, entry := range entries {
		scannedFiles++
		mediaType := detectMediaType(entry.RelPath)
		if mediaType == mediaUnknown {
			nonMediaSkipped++
			continue
		}
		switch mediaType {
		case mediaImage:
			scannedImages++
		case mediaVideo:
			scannedVideos++
		case mediaRaw:
			scannedRaw++
		}

		meta := FileMeta{
			Size:    entry.Info.Size(),
			ModUnix: entry.Info.ModTime().Unix(),
		}
		if prev, ok := state.Files[entry.RelPath]; ok && prev == meta {
			unchangedSkipped++
			newStateFiles[entry.RelPath] = prev
			continue
		}

		dst, err := buildMediaDestinationPath(config.Dest, importDate, entry.RelPath, mediaType, usedDestPaths)
		if err != nil {
			return err
		}
		pending = append(pending, PendingCopy{
			Entry:    entry,
			Meta:     meta,
			DestPath: dst,
			Type:     mediaType,
		})
		newStateFiles[entry.RelPath] = meta
	}

	if !config.DryRun {
		if hasPendingType(pending, mediaImage) {
			if err := os.MkdirAll(filepath.Join(config.Dest, "images", importDate), 0o755); err != nil {
				return fmt.Errorf("create image folder: %w", err)
			}
		}
		if hasPendingType(pending, mediaVideo) {
			if err := os.MkdirAll(filepath.Join(config.Dest, "videos", importDate), 0o755); err != nil {
				return fmt.Errorf("create video folder: %w", err)
			}
		}
		if hasPendingType(pending, mediaRaw) {
			if err := os.MkdirAll(filepath.Join(config.Dest, "raw", importDate), 0o755); err != nil {
				return fmt.Errorf("create raw folder: %w", err)
			}
		}

		total := len(pending)
		bytesCopied := int64(0)
		copyStart := time.Now()
		for i, p := range pending {
			if err := copyFile(p.Entry.AbsPath, p.DestPath, p.Entry.Info.ModTime()); err != nil {
				return fmt.Errorf("copy '%s': %w", p.Entry.RelPath, err)
			}
			bytesCopied += p.Meta.Size
			switch p.Type {
			case mediaImage:
				copiedImages++
			case mediaVideo:
				copiedVideos++
			case mediaRaw:
				copiedRaw++
			}
			fmt.Printf("\r%s %d/%d files", renderProgressBar(i+1, total, 24), i+1, total)
		}
		if total > 0 {
			fmt.Println()
		}
		copyDuration := time.Since(copyStart)
		printTransferStats(bytesCopied, copyDuration, false)
	} else {
		bytesPlanned := int64(0)
		for _, p := range pending {
			bytesPlanned += p.Meta.Size
			switch p.Type {
			case mediaImage:
				copiedImages++
			case mediaVideo:
				copiedVideos++
			case mediaRaw:
				copiedRaw++
			}
		}
		printTransferStats(bytesPlanned, 0, true)
	}

	totalCopied := copiedImages + copiedVideos + copiedRaw
	totalSkipped := unchangedSkipped + nonMediaSkipped

	cardID := detectCardID(*source)
	state.CardID = cardID
	state.LastImportTime = time.Now().UTC().Format(time.RFC3339)
	state.Files = newStateFiles

	if !config.DryRun {
		if err := saveState(stateAbsPath, state); err != nil {
			return err
		}
	}

	fmt.Printf("Source: %s\n", *source)
	fmt.Printf("Destination: %s\n", config.Dest)
	fmt.Printf("Scanned files: %d\n", scannedFiles)
	fmt.Printf("Media detected: %d images, %d videos, %d raw\n", scannedImages, scannedVideos, scannedRaw)
	fmt.Printf("Copied: %d (%d images, %d videos, %d raw)\n", totalCopied, copiedImages, copiedVideos, copiedRaw)
	fmt.Printf("Skipped: %d (%d unchanged, %d non-media)\n", totalSkipped, unchangedSkipped, nonMediaSkipped)
	fmt.Printf("Elapsed: %s\n", formatDuration(time.Since(startTime)))
	if config.DryRun {
		fmt.Println("Mode: dry-run (no files copied, state not updated)")
	} else {
		fmt.Printf("State updated: %s\n", stateAbsPath)
	}

	return nil
}

func runRaw(args []string) error {
	if len(args) == 0 {
		return runRawWizard()
	}

	switch args[0] {
	case "wizard":
		return runRawWizard()
	case "help", "-h", "--help":
		printRawUsage()
		return nil
	default:
		return fmt.Errorf("unknown raw command: %s", args[0])
	}
}

func runRawWizard() error {
	config, _, err := loadConfig()
	if err != nil {
		return err
	}
	if strings.TrimSpace(config.Dest) == "" {
		return errors.New("destination is not set; run 'sdsync config --dest <path>' first")
	}
	if err := ensureDir(config.Dest); err != nil {
		return fmt.Errorf("destination unavailable: %w", err)
	}

	reader := bufio.NewReader(os.Stdin)
	defaultWorkDir, err := defaultRawWorkDir()
	if err != nil {
		return err
	}

	fmt.Println("RAW workflow wizard")
	fmt.Println("Queue RAW files into batches, stage next batch, and cleanup RAWs while keeping sidecars.")
	fmt.Println()

	workDir, err := promptString(reader, "Local RAW work directory", defaultWorkDir)
	if err != nil {
		return err
	}

	state, stateErr := loadRawWorkflowState(workDir)
	if stateErr != nil && !errors.Is(stateErr, os.ErrNotExist) {
		return stateErr
	}

	for {
		fmt.Println()
		if stateErr == nil {
			printRawWorkflowStatus(state)
			actionOptions := []string{
				"Stage next batch",
				"Load a specific batch into active workspace",
				"Restore a cleaned batch",
				"Cleanup a staged batch (delete RAW, keep sidecars)",
				"Purge archived sidecars",
				"Start a new queue",
				"Exit",
			}
			actionIdx, err := promptSelect(reader, "Choose action", actionOptions, 0)
			if err != nil {
				return err
			}

			switch actionIdx {
			case 0:
				batch, files, bytesCopied, err := stageNextRawBatch(&state)
				if err != nil {
					if errors.Is(err, errNoPendingRawBatches) {
						fmt.Println("No pending batches left to stage.")
						continue
					}
					return err
				}
				if err := saveRawWorkflowState(workDir, state); err != nil {
					return err
				}
				fmt.Printf("Loaded batch %s into active workspace: %d RAW files (%s) -> %s\n", rawBatchName(batch), files, formatBytes(bytesCopied), activeRawWorkspacePath(state.WorkDir))
			case 1:
				batches := stageableRawBatches(state)
				if len(batches) == 0 {
					fmt.Println("No batches available to load.")
					continue
				}
				batchOptions := make([]string, 0, len(batches))
				defaultIdx := 0
				for i, batch := range batches {
					status := rawBatchStatusLabel(state, batch)
					batchOptions = append(batchOptions, fmt.Sprintf("%s (%d files, %s)", rawBatchName(batch), rawBatchTotalCount(state, batch), status))
					if batch == state.ActiveBatch {
						defaultIdx = i
					}
				}
				choiceIdx, err := promptSelect(reader, "Select batch to load", batchOptions, defaultIdx)
				if err != nil {
					return err
				}
				batch := batches[choiceIdx]
				loaded, bytesCopied, err := loadRawBatchIntoActiveWorkspace(&state, batch)
				if err != nil {
					return err
				}
				if err := saveRawWorkflowState(workDir, state); err != nil {
					return err
				}
				fmt.Printf("Loaded batch %s into active workspace: %d RAW files (%s) -> %s\n", rawBatchName(batch), loaded, formatBytes(bytesCopied), activeRawWorkspacePath(state.WorkDir))
			case 2:
				batches := cleanedRawBatches(state)
				if len(batches) == 0 {
					fmt.Println("No cleaned batches available to restore.")
					continue
				}
				batchOptions := make([]string, 0, len(batches))
				for _, batch := range batches {
					batchOptions = append(batchOptions, fmt.Sprintf("%s (%d cleaned files)", rawBatchName(batch), rawBatchCleanedCount(state, batch)))
				}
				choiceIdx, err := promptSelect(reader, "Select batch to restore", batchOptions, 0)
				if err != nil {
					return err
				}
				batch := batches[choiceIdx]
				restored, bytesCopied, err := restoreRawBatch(&state, batch)
				if err != nil {
					return err
				}
				if err := saveRawWorkflowState(workDir, state); err != nil {
					return err
				}
				fmt.Printf("Restored batch %s into active workspace: %d RAW files (%s) -> %s\n", rawBatchName(batch), restored, formatBytes(bytesCopied), activeRawWorkspacePath(state.WorkDir))
			case 3:
				batches := stagedRawBatches(state)
				if len(batches) == 0 {
					fmt.Println("No staged batches available to cleanup.")
					continue
				}
				batchOptions := make([]string, 0, len(batches))
				for _, batch := range batches {
					batchOptions = append(batchOptions, fmt.Sprintf("%s (%d staged files)", rawBatchName(batch), rawBatchStagedCount(state, batch)))
				}
				choiceIdx, err := promptSelect(reader, "Select batch to cleanup", batchOptions, 0)
				if err != nil {
					return err
				}
				batch := batches[choiceIdx]
				removed, err := cleanupRawBatch(&state, batch)
				if err != nil {
					return err
				}
				if err := saveRawWorkflowState(workDir, state); err != nil {
					return err
				}
				fmt.Printf("Cleaned batch %s: removed %d RAW files and archived sidecars\n", rawBatchName(batch), removed)
			case 4:
				days, err := promptInt(reader, "Purge sidecars older than how many days? (0 = purge all)", 30)
				if err != nil {
					return err
				}
				if days < 0 {
					fmt.Println("Days must be 0 or greater")
					continue
				}
				removedArchived, bytesArchived, err := purgeArchivedSidecars(state.WorkDir, days)
				if err != nil {
					return err
				}
				removedWorkspace, bytesWorkspace, err := purgeWorkspaceSidecars(state, days)
				if err != nil {
					return err
				}
				removed := removedArchived + removedWorkspace
				bytesRemoved := bytesArchived + bytesWorkspace
				if removed == 0 {
					fmt.Println("No sidecar files matched purge criteria.")
				} else {
					fmt.Printf("Purged %d sidecar files (%s): %d archived, %d workspace\n", removed, formatBytes(bytesRemoved), removedArchived, removedWorkspace)
				}
			case 5:
				newState, err := runRawQueueWizard(reader, config.Dest, workDir)
				if err != nil {
					return err
				}
				state = newState
				stateErr = nil
			case 6:
				return nil
			default:
				fmt.Println("Invalid selection")
			}
			continue
		}

		fmt.Println("No RAW queue found yet.")
		actionOptions := []string{"Create queue", "Exit"}
		actionIdx, err := promptSelect(reader, "Choose action", actionOptions, 0)
		if err != nil {
			return err
		}
		switch actionIdx {
		case 0:
			newState, err := runRawQueueWizard(reader, config.Dest, workDir)
			if err != nil {
				return err
			}
			state = newState
			stateErr = nil
		case 1:
			return nil
		default:
			fmt.Println("Invalid selection")
		}
	}
}

func runRawQueueWizard(reader *bufio.Reader, destRoot, workDir string) (RawWorkflowState, error) {
	defaultDate := time.Now().Format(defaultDateFolderFormat)
	if latest, err := latestImportDate(destRoot); err == nil && strings.TrimSpace(latest) != "" {
		defaultDate = latest
	}

	importDate := defaultDate
	dates, err := listImportDates(destRoot)
	if err != nil {
		return RawWorkflowState{}, fmt.Errorf("list import dates: %w", err)
	}
	if len(dates) > 0 {
		dateOptions := append([]string(nil), dates...)
		dateOptions = append(dateOptions, "Enter custom date folder")
		dateIdx, err := promptSelect(reader, "Select import date folder", dateOptions, 0)
		if err != nil {
			return RawWorkflowState{}, err
		}
		if dateIdx == len(dateOptions)-1 {
			importDate, err = promptString(reader, "Import date folder", defaultDate)
			if err != nil {
				return RawWorkflowState{}, err
			}
		} else {
			importDate = dates[dateIdx]
		}
	} else {
		importDate, err = promptString(reader, "Import date folder", defaultDate)
		if err != nil {
			return RawWorkflowState{}, err
		}
	}

	defaultRawDir := filepath.Join(destRoot, "raw", strings.TrimSpace(importDate))
	rawDir, err := promptString(reader, "RAW archive directory", defaultRawDir)
	if err != nil {
		return RawWorkflowState{}, err
	}
	if err := ensureDir(rawDir); err != nil {
		return RawWorkflowState{}, fmt.Errorf("raw archive directory unavailable: %w", err)
	}

	batchFiles, err := promptInt(reader, "Files per batch", 200)
	if err != nil {
		return RawWorkflowState{}, err
	}
	if batchFiles <= 0 {
		return RawWorkflowState{}, errors.New("files per batch must be greater than zero")
	}

	batchGB, err := promptFloat(reader, "Max batch size in GB", 50)
	if err != nil {
		return RawWorkflowState{}, err
	}
	if batchGB <= 0 {
		return RawWorkflowState{}, errors.New("max batch size must be greater than zero")
	}
	batchBytes := int64(batchGB * 1024 * 1024 * 1024)

	defaultSidecars := strings.Join(defaultSidecarExtensions(), ",")
	sidecarsText, err := promptString(reader, "Sidecar extensions to keep", defaultSidecars)
	if err != nil {
		return RawWorkflowState{}, err
	}
	sidecars := parseExtensionList(sidecarsText)
	if len(sidecars) == 0 {
		sidecars = defaultSidecarExtensions()
	}

	removedRaw, err := wipeRawFilesInWorkDir(workDir)
	if err != nil {
		return RawWorkflowState{}, err
	}
	if removedRaw > 0 {
		fmt.Printf("Cleared %d RAW files from active workspace: %s\n", removedRaw, activeRawWorkspacePath(workDir))
	}

	state, err := createRawWorkflowState(rawDir, workDir, batchFiles, batchBytes, sidecars)
	if err != nil {
		return RawWorkflowState{}, err
	}
	if err := saveRawWorkflowState(workDir, state); err != nil {
		return RawWorkflowState{}, err
	}

	totalBatches := rawBatchCount(state)
	fmt.Printf("Queue created: %d RAW files across %d batches\n", len(state.Files), totalBatches)

	batch, files, bytesCopied, err := stageNextRawBatch(&state)
	if err != nil {
		if errors.Is(err, errNoPendingRawBatches) {
			return state, nil
		}
		return RawWorkflowState{}, err
	}
	if err := saveRawWorkflowState(workDir, state); err != nil {
		return RawWorkflowState{}, err
	}
	fmt.Printf("Loaded batch %s into active workspace: %d RAW files (%s) -> %s\n", rawBatchName(batch), files, formatBytes(bytesCopied), activeRawWorkspacePath(workDir))
	return state, nil
}

func promptString(reader *bufio.Reader, label, defaultValue string) (string, error) {
	fmt.Printf("%s [%s]: ", label, defaultValue)
	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("read input: %w", err)
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return defaultValue, nil
	}
	return line, nil
}

func promptSelect(reader *bufio.Reader, title string, options []string, defaultIdx int) (int, error) {
	if len(options) == 0 {
		return 0, errors.New("no options available")
	}
	if defaultIdx < 0 || defaultIdx >= len(options) {
		defaultIdx = 0
	}
	if !stdinIsTerminal() {
		fmt.Println(title)
		for i, option := range options {
			fmt.Printf("  %d) %s\n", i+1, option)
		}
		value, err := promptString(reader, "Select option", fmt.Sprintf("%d", defaultIdx+1))
		if err != nil {
			return 0, err
		}
		idx, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || idx < 1 || idx > len(options) {
			return 0, errors.New("invalid selection")
		}
		return idx - 1, nil
	}

	return promptSelectTTY(title, options, defaultIdx)
}

func promptSelectTTY(title string, options []string, defaultIdx int) (int, error) {
	fd := int(os.Stdin.Fd())
	original, err := getTermios(fd)
	if err != nil {
		return 0, err
	}
	raw := original
	raw.Lflag &^= syscall.ICANON | syscall.ECHO
	raw.Iflag &^= syscall.ICRNL | syscall.IXON
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0
	if err := setTermios(fd, &raw); err != nil {
		return 0, err
	}
	defer setTermios(fd, &original)

	fmt.Print("\033[?25l")
	defer fmt.Print("\033[?25h")

	selected := defaultIdx
	prevLines := 0
	render := func() {
		lines := make([]string, 0, len(options)+3)
		lines = append(lines, title)
		lines = append(lines, "Use up/down or j/k, then Space or Enter to select. Press q to cancel.")
		for i, option := range options {
			prefix := "  "
			if i == selected {
				prefix = "> "
			}
			lines = append(lines, prefix+option)
		}
		prevLines = redrawMenu(lines, prevLines)
	}

	render()
	buf := make([]byte, 1)
	for {
		if _, err := os.Stdin.Read(buf); err != nil {
			return 0, fmt.Errorf("read selection: %w", err)
		}
		b := buf[0]
		switch b {
		case 'k':
			if selected > 0 {
				selected--
				render()
			}
		case 'j':
			if selected < len(options)-1 {
				selected++
				render()
			}
		case ' ', '\r', '\n':
			fmt.Println()
			return selected, nil
		case 'q', 3:
			fmt.Println()
			return 0, errors.New("selection cancelled")
		case 27:
			seq := make([]byte, 2)
			n, err := os.Stdin.Read(seq)
			if err != nil || n < 2 {
				continue
			}
			if seq[0] != '[' {
				continue
			}
			switch seq[1] {
			case 'A':
				if selected > 0 {
					selected--
					render()
				}
			case 'B':
				if selected < len(options)-1 {
					selected++
					render()
				}
			}
		}
	}
}

func redrawMenu(lines []string, previous int) int {
	if previous > 0 {
		fmt.Printf("\033[%dA", previous)
	}
	max := previous
	if len(lines) > max {
		max = len(lines)
	}
	for i := 0; i < max; i++ {
		fmt.Print("\r\033[2K")
		if i < len(lines) {
			fmt.Print(lines[i])
		}
		fmt.Print("\n")
	}
	return max
}

func stdinIsTerminal() bool {
	info, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}

func getTermios(fd int) (syscall.Termios, error) {
	state := syscall.Termios{}
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCGETA), uintptr(unsafe.Pointer(&state)), 0, 0, 0)
	if errno != 0 {
		return syscall.Termios{}, errno
	}
	return state, nil
}

func setTermios(fd int, state *syscall.Termios) error {
	_, _, errno := syscall.Syscall6(syscall.SYS_IOCTL, uintptr(fd), uintptr(syscall.TIOCSETA), uintptr(unsafe.Pointer(state)), 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func promptInt(reader *bufio.Reader, label string, defaultValue int) (int, error) {
	v, err := promptString(reader, label, fmt.Sprintf("%d", defaultValue))
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("invalid integer for %s", label)
	}
	return parsed, nil
}

func promptFloat(reader *bufio.Reader, label string, defaultValue float64) (float64, error) {
	v, err := promptString(reader, label, fmt.Sprintf("%.0f", defaultValue))
	if err != nil {
		return 0, err
	}
	parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return 0, fmt.Errorf("invalid number for %s", label)
	}
	return parsed, nil
}

func defaultRawWorkDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, "Pictures", "sdsync-raw-work"), nil
}

func latestImportDate(destRoot string) (string, error) {
	dates, err := listImportDates(destRoot)
	if err != nil {
		return "", err
	}
	if len(dates) == 0 {
		return "", nil
	}
	return dates[0], nil
}

func listImportDates(destRoot string) ([]string, error) {
	entries, err := os.ReadDir(destRoot)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := strings.TrimSpace(entry.Name())
		if len(name) != len(defaultDateFolderFormat) {
			continue
		}
		if _, err := time.Parse(defaultDateFolderFormat, name); err != nil {
			continue
		}
		rawDir := filepath.Join(destRoot, "raw", name)
		if err := ensureDir(rawDir); err != nil {
			continue
		}
		candidates = append(candidates, name)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	sort.Strings(candidates)
	for i, j := 0, len(candidates)-1; i < j; i, j = i+1, j-1 {
		candidates[i], candidates[j] = candidates[j], candidates[i]
	}
	return candidates, nil
}

func defaultSidecarExtensions() []string {
	return []string{".xmp", ".dop", ".pp3", ".cos", ".on1"}
}

func parseExtensionList(csv string) []string {
	parts := strings.Split(csv, ",")
	seen := map[string]struct{}{}
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		ext := strings.ToLower(strings.TrimSpace(part))
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		if _, ok := seen[ext]; ok {
			continue
		}
		seen[ext] = struct{}{}
		out = append(out, ext)
	}
	return out
}

func createRawWorkflowState(archiveRawDir, workDir string, batchFiles int, batchBytes int64, sidecars []string) (RawWorkflowState, error) {
	entries, err := scanRawArchive(archiveRawDir)
	if err != nil {
		return RawWorkflowState{}, err
	}

	now := time.Now().UTC().Format(time.RFC3339)
	state := RawWorkflowState{
		Version:           1,
		ArchiveRawDir:     archiveRawDir,
		WorkDir:           workDir,
		ActiveBatch:       0,
		BatchFiles:        batchFiles,
		BatchBytes:        batchBytes,
		SidecarExtensions: append([]string(nil), sidecars...),
		CreatedAt:         now,
		UpdatedAt:         now,
		Files:             entries,
	}

	assignRawBatches(&state)
	return state, nil
}

func scanRawArchive(rawDir string) ([]RawWorkflowFile, error) {
	out := make([]RawWorkflowFile, 0)
	err := filepath.WalkDir(rawDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		if isAlwaysIgnoredName(d.Name()) {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if _, ok := rawExtensions[ext]; !ok {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(rawDir, path)
		if err != nil {
			return err
		}
		out = append(out, RawWorkflowFile{
			RelPath: filepath.ToSlash(rel),
			Size:    info.Size(),
			ModUnix: info.ModTime().Unix(),
			Status:  rawStatusPending,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan raw archive: %w", err)
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].ModUnix == out[j].ModUnix {
			return out[i].RelPath < out[j].RelPath
		}
		return out[i].ModUnix < out[j].ModUnix
	})
	return out, nil
}

func assignRawBatches(state *RawWorkflowState) {
	batch := 1
	filesInBatch := 0
	bytesInBatch := int64(0)

	for i := range state.Files {
		f := &state.Files[i]
		if filesInBatch > 0 {
			hitFileLimit := state.BatchFiles > 0 && filesInBatch >= state.BatchFiles
			hitSizeLimit := state.BatchBytes > 0 && bytesInBatch+f.Size > state.BatchBytes
			if hitFileLimit || hitSizeLimit {
				batch++
				filesInBatch = 0
				bytesInBatch = 0
			}
		}

		f.Batch = batch
		f.Status = rawStatusPending
		filesInBatch++
		bytesInBatch += f.Size
	}
}

func rawStatePath(workDir string) string {
	return filepath.Join(workDir, ".sdsync-raw-workflow.json")
}

func loadRawWorkflowState(workDir string) (RawWorkflowState, error) {
	path := rawStatePath(workDir)
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return RawWorkflowState{}, os.ErrNotExist
		}
		return RawWorkflowState{}, fmt.Errorf("read raw workflow state: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return RawWorkflowState{}, errors.New("raw workflow state is empty")
	}

	var state RawWorkflowState
	if err := json.Unmarshal(data, &state); err != nil {
		return RawWorkflowState{}, fmt.Errorf("parse raw workflow state: %w", err)
	}
	if state.Version == 0 {
		state.Version = 1
	}
	if state.Files == nil {
		state.Files = []RawWorkflowFile{}
	}
	if strings.TrimSpace(state.WorkDir) == "" {
		state.WorkDir = workDir
	}
	if state.ActiveBatch < 0 {
		state.ActiveBatch = 0
	}
	return state, nil
}

func saveRawWorkflowState(workDir string, state RawWorkflowState) error {
	state.WorkDir = workDir
	state.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	path := rawStatePath(workDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create raw state dir: %w", err)
	}
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal raw workflow state: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write raw workflow state: %w", err)
	}
	return nil
}

var errNoPendingRawBatches = errors.New("no pending raw batches")

func loadRawBatchIntoActiveWorkspace(state *RawWorkflowState, batch int) (int, int64, error) {
	if batch <= 0 {
		return 0, 0, errors.New("batch must be greater than zero")
	}
	workspace := activeRawWorkspacePath(state.WorkDir)
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return 0, 0, fmt.Errorf("create active workspace: %w", err)
	}
	if state.ActiveBatch > 0 && state.ActiveBatch != batch {
		if _, err := archiveSidecarsForBatch(*state, state.ActiveBatch); err != nil {
			return 0, 0, err
		}
	}
	if err := removeAllRawFromActiveWorkspace(*state); err != nil {
		return 0, 0, err
	}
	if err := removeAllManagedSidecarsFromActiveWorkspace(*state); err != nil {
		return 0, 0, err
	}

	loaded := 0
	bytesCopied := int64(0)
	for i := range state.Files {
		f := &state.Files[i]
		if f.Batch != batch {
			continue
		}
		if f.Status == rawStatusCleaned {
			continue
		}

		src := filepath.Join(state.ArchiveRawDir, filepath.FromSlash(f.RelPath))
		dst := filepath.Join(workspace, filepath.FromSlash(f.RelPath))
		if err := copyFile(src, dst, time.Unix(f.ModUnix, 0)); err != nil {
			return loaded, bytesCopied, fmt.Errorf("load raw file '%s': %w", f.RelPath, err)
		}
		f.Status = rawStatusStaged
		loaded++
		bytesCopied += f.Size
	}
	if _, err := restoreArchivedSidecarsForBatch(*state, batch); err != nil {
		return 0, 0, err
	}

	state.ActiveBatch = batch
	return loaded, bytesCopied, nil
}

func removeAllRawFromActiveWorkspace(state RawWorkflowState) error {
	workspace := activeRawWorkspacePath(state.WorkDir)
	for _, f := range state.Files {
		dst := filepath.Join(workspace, filepath.FromSlash(f.RelPath))
		err := os.Remove(dst)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove raw file '%s': %w", dst, err)
		}
		removeEmptyParentDirs(filepath.Dir(dst), workspace)
	}
	return nil
}

func removeAllManagedSidecarsFromActiveWorkspace(state RawWorkflowState) error {
	workspace := activeRawWorkspacePath(state.WorkDir)
	for _, f := range state.Files {
		for _, sideExt := range state.SidecarExtensions {
			for _, relSidecar := range sidecarRelativeCandidates(f.RelPath, sideExt) {
				dst := filepath.Join(workspace, filepath.FromSlash(relSidecar))
				err := os.Remove(dst)
				if err != nil && !errors.Is(err, os.ErrNotExist) {
					return fmt.Errorf("remove sidecar '%s': %w", dst, err)
				}
				removeEmptyParentDirs(filepath.Dir(dst), workspace)
			}
		}
	}
	return nil
}

func sidecarArchiveRoot(workDir string) string {
	return filepath.Join(workDir, ".sdsync-sidecars")
}

func sidecarArchivePath(workDir string, batch int, relSidecarPath string) string {
	return filepath.Join(sidecarArchiveRoot(workDir), rawBatchName(batch), filepath.FromSlash(relSidecarPath))
}

func archiveSidecarsForBatch(state RawWorkflowState, batch int) (int, error) {
	workspace := activeRawWorkspacePath(state.WorkDir)
	archived := 0
	for _, f := range state.Files {
		if f.Batch != batch {
			continue
		}
		for _, sideExt := range state.SidecarExtensions {
			for _, relSidecar := range sidecarRelativeCandidates(f.RelPath, sideExt) {
				src := filepath.Join(workspace, filepath.FromSlash(relSidecar))
				if _, err := os.Stat(src); err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return archived, fmt.Errorf("check sidecar '%s': %w", src, err)
				}
				dst := sidecarArchivePath(state.WorkDir, batch, relSidecar)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return archived, fmt.Errorf("create sidecar archive dir: %w", err)
				}
				if err := os.Rename(src, dst); err != nil {
					if err := copyFile(src, dst, time.Now()); err != nil {
						return archived, fmt.Errorf("archive sidecar '%s': %w", src, err)
					}
					if err := os.Remove(src); err != nil {
						return archived, fmt.Errorf("remove source sidecar '%s': %w", src, err)
					}
				}
				archived++
				removeEmptyParentDirs(filepath.Dir(src), workspace)
			}
		}
	}
	return archived, nil
}

func restoreArchivedSidecarsForBatch(state RawWorkflowState, batch int) (int, error) {
	workspace := activeRawWorkspacePath(state.WorkDir)
	restored := 0
	for _, f := range state.Files {
		if f.Batch != batch {
			continue
		}
		for _, sideExt := range state.SidecarExtensions {
			for _, relSidecar := range sidecarRelativeCandidates(f.RelPath, sideExt) {
				src := sidecarArchivePath(state.WorkDir, batch, relSidecar)
				if _, err := os.Stat(src); err != nil {
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					return restored, fmt.Errorf("check archived sidecar '%s': %w", src, err)
				}
				dst := filepath.Join(workspace, filepath.FromSlash(relSidecar))
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return restored, fmt.Errorf("create sidecar restore dir: %w", err)
				}
				if err := os.Rename(src, dst); err != nil {
					if err := copyFile(src, dst, time.Now()); err != nil {
						return restored, fmt.Errorf("restore sidecar '%s': %w", src, err)
					}
					if err := os.Remove(src); err != nil {
						return restored, fmt.Errorf("remove archived sidecar '%s': %w", src, err)
					}
				}
				restored++
				removeEmptyParentDirs(filepath.Dir(src), sidecarArchiveRoot(state.WorkDir))
			}
		}
	}
	return restored, nil
}

func sidecarRelativeCandidates(rawRelPath, sideExt string) []string {
	baseWithExt := rawRelPath + sideExt
	trimmed := strings.TrimSuffix(rawRelPath, filepath.Ext(rawRelPath)) + sideExt
	if baseWithExt == trimmed {
		return []string{baseWithExt}
	}
	return []string{baseWithExt, trimmed}
}

func purgeWorkspaceSidecars(state RawWorkflowState, olderThanDays int) (int, int64, error) {
	workspace := activeRawWorkspacePath(state.WorkDir)
	archiveRoot := sidecarArchiveRoot(state.WorkDir)
	preserve := map[string]struct{}{}
	if state.ActiveBatch > 0 {
		for _, f := range state.Files {
			if f.Batch != state.ActiveBatch {
				continue
			}
			for _, sideExt := range state.SidecarExtensions {
				for _, relSidecar := range sidecarRelativeCandidates(f.RelPath, sideExt) {
					preserve[filepath.Clean(filepath.Join(workspace, filepath.FromSlash(relSidecar)))] = struct{}{}
				}
			}
		}
	}

	cutoff := time.Time{}
	if olderThanDays > 0 {
		cutoff = time.Now().AddDate(0, 0, -olderThanDays)
	}
	removed := 0
	bytesRemoved := int64(0)
	err := filepath.WalkDir(workspace, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			cleanPath := filepath.Clean(path)
			if cleanPath == filepath.Clean(archiveRoot) || strings.HasPrefix(cleanPath, filepath.Clean(archiveRoot)+string(os.PathSeparator)) {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		found := false
		for _, sideExt := range state.SidecarExtensions {
			if ext == strings.ToLower(sideExt) {
				found = true
				break
			}
		}
		if !found {
			return nil
		}
		cleanPath := filepath.Clean(path)
		if _, keep := preserve[cleanPath]; keep {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !cutoff.IsZero() && info.ModTime().After(cutoff) {
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed++
		bytesRemoved += info.Size()
		removeEmptyParentDirs(filepath.Dir(path), workspace)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, bytesRemoved, fmt.Errorf("purge workspace sidecars: %w", err)
	}
	return removed, bytesRemoved, nil
}

func purgeArchivedSidecars(workDir string, olderThanDays int) (int, int64, error) {
	root := sidecarArchiveRoot(workDir)
	if olderThanDays < 0 {
		return 0, 0, errors.New("olderThanDays must be >= 0")
	}
	cutoff := time.Time{}
	if olderThanDays > 0 {
		cutoff = time.Now().AddDate(0, 0, -olderThanDays)
	}

	removed := 0
	bytesRemoved := int64(0)
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if !cutoff.IsZero() && info.ModTime().After(cutoff) {
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed++
		bytesRemoved += info.Size()
		removeEmptyParentDirs(filepath.Dir(path), root)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, bytesRemoved, fmt.Errorf("purge archived sidecars: %w", err)
	}
	return removed, bytesRemoved, nil
}

func wipeRawFilesInWorkDir(workDir string) (int, error) {
	removed := 0
	err := filepath.WalkDir(workDir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if _, ok := rawExtensions[ext]; !ok {
			return nil
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		removed++
		removeEmptyParentDirs(filepath.Dir(path), workDir)
		return nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return removed, fmt.Errorf("wipe raw files in work directory: %w", err)
	}
	return removed, nil
}

func stageNextRawBatch(state *RawWorkflowState) (int, int, int64, error) {
	next := 0
	for _, file := range state.Files {
		if file.Status != rawStatusPending {
			continue
		}
		if next == 0 || file.Batch < next {
			next = file.Batch
		}
	}
	if next == 0 {
		return 0, 0, 0, errNoPendingRawBatches
	}

	filesCopied, bytesCopied, err := loadRawBatchIntoActiveWorkspace(state, next)
	if err != nil {
		return 0, 0, 0, err
	}
	return next, filesCopied, bytesCopied, nil
}

func cleanupRawBatch(state *RawWorkflowState, batch int) (int, error) {
	if batch <= 0 {
		return 0, errors.New("batch must be greater than zero")
	}

	removed := 0
	workspace := activeRawWorkspacePath(state.WorkDir)
	if _, err := archiveSidecarsForBatch(*state, batch); err != nil {
		return 0, err
	}

	for i := range state.Files {
		f := &state.Files[i]
		if f.Batch != batch {
			continue
		}
		if f.Status != rawStatusStaged {
			continue
		}

		dst := filepath.Join(workspace, filepath.FromSlash(f.RelPath))
		err := os.Remove(dst)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, fmt.Errorf("remove raw file '%s': %w", dst, err)
		}
		f.Status = rawStatusCleaned
		removed++
		removeEmptyParentDirs(filepath.Dir(dst), workspace)
	}

	if state.ActiveBatch == batch {
		state.ActiveBatch = 0
	}
	return removed, nil
}

func restoreRawBatch(state *RawWorkflowState, batch int) (int, int64, error) {
	if batch <= 0 {
		return 0, 0, errors.New("batch must be greater than zero")
	}

	workspace := activeRawWorkspacePath(state.WorkDir)
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		return 0, 0, fmt.Errorf("create active workspace: %w", err)
	}
	if err := removeAllRawFromActiveWorkspace(*state); err != nil {
		return 0, 0, err
	}
	if err := removeAllManagedSidecarsFromActiveWorkspace(*state); err != nil {
		return 0, 0, err
	}

	restored := 0
	bytesCopied := int64(0)
	for i := range state.Files {
		f := &state.Files[i]
		if f.Batch != batch || f.Status != rawStatusCleaned {
			continue
		}

		src := filepath.Join(state.ArchiveRawDir, filepath.FromSlash(f.RelPath))
		dst := filepath.Join(workspace, filepath.FromSlash(f.RelPath))
		if err := copyFile(src, dst, time.Unix(f.ModUnix, 0)); err != nil {
			return restored, bytesCopied, fmt.Errorf("restore raw file '%s': %w", f.RelPath, err)
		}

		f.Status = rawStatusStaged
		restored++
		bytesCopied += f.Size
	}
	state.ActiveBatch = batch
	if _, err := restoreArchivedSidecarsForBatch(*state, batch); err != nil {
		return 0, 0, err
	}
	return restored, bytesCopied, nil
}

func removeEmptyParentDirs(dir, stopAt string) {
	current := filepath.Clean(dir)
	limit := filepath.Clean(stopAt)
	for current != "." && current != string(os.PathSeparator) {
		if current == limit {
			break
		}
		entries, err := os.ReadDir(current)
		if err != nil || len(entries) > 0 {
			break
		}
		if err := os.Remove(current); err != nil {
			break
		}
		current = filepath.Dir(current)
	}
}

func rawBatchName(batch int) string {
	return fmt.Sprintf("batch-%04d", batch)
}

func activeRawWorkspacePath(workDir string) string {
	return workDir
}

func rawBatchCount(state RawWorkflowState) int {
	maxBatch := 0
	for _, f := range state.Files {
		if f.Batch > maxBatch {
			maxBatch = f.Batch
		}
	}
	return maxBatch
}

func firstStagedRawBatch(state RawWorkflowState) int {
	batch := 0
	for _, file := range state.Files {
		if file.Status != rawStatusStaged {
			continue
		}
		if batch == 0 || file.Batch < batch {
			batch = file.Batch
		}
	}
	return batch
}

func stagedRawBatches(state RawWorkflowState) []int {
	seen := map[int]struct{}{}
	out := make([]int, 0)
	for _, file := range state.Files {
		if file.Status != rawStatusStaged {
			continue
		}
		if _, ok := seen[file.Batch]; ok {
			continue
		}
		seen[file.Batch] = struct{}{}
		out = append(out, file.Batch)
	}
	sort.Ints(out)
	return out
}

func cleanedRawBatches(state RawWorkflowState) []int {
	seen := map[int]struct{}{}
	out := make([]int, 0)
	for _, file := range state.Files {
		if file.Status != rawStatusCleaned {
			continue
		}
		if _, ok := seen[file.Batch]; ok {
			continue
		}
		seen[file.Batch] = struct{}{}
		out = append(out, file.Batch)
	}
	sort.Ints(out)
	return out
}

func stageableRawBatches(state RawWorkflowState) []int {
	seen := map[int]struct{}{}
	out := make([]int, 0)
	for _, file := range state.Files {
		if file.Status == rawStatusCleaned {
			continue
		}
		if _, ok := seen[file.Batch]; ok {
			continue
		}
		seen[file.Batch] = struct{}{}
		out = append(out, file.Batch)
	}
	sort.Ints(out)
	return out
}

func rawBatchStagedCount(state RawWorkflowState, batch int) int {
	count := 0
	for _, file := range state.Files {
		if file.Batch == batch && file.Status == rawStatusStaged {
			count++
		}
	}
	return count
}

func rawBatchCleanedCount(state RawWorkflowState, batch int) int {
	count := 0
	for _, file := range state.Files {
		if file.Batch == batch && file.Status == rawStatusCleaned {
			count++
		}
	}
	return count
}

func rawBatchTotalCount(state RawWorkflowState, batch int) int {
	count := 0
	for _, file := range state.Files {
		if file.Batch == batch {
			count++
		}
	}
	return count
}

func rawBatchStatusLabel(state RawWorkflowState, batch int) string {
	if batch == state.ActiveBatch {
		return "active"
	}
	hasPending := false
	hasStaged := false
	hasCleaned := false
	for _, file := range state.Files {
		if file.Batch != batch {
			continue
		}
		switch file.Status {
		case rawStatusPending:
			hasPending = true
		case rawStatusStaged:
			hasStaged = true
		case rawStatusCleaned:
			hasCleaned = true
		}
	}
	if hasPending {
		return "pending"
	}
	if hasStaged {
		return "staged"
	}
	if hasCleaned {
		return "cleaned"
	}
	return "unknown"
}

func printRawWorkflowStatus(state RawWorkflowState) {
	pending := 0
	staged := 0
	cleaned := 0
	for _, file := range state.Files {
		switch file.Status {
		case rawStatusPending:
			pending++
		case rawStatusStaged:
			staged++
		case rawStatusCleaned:
			cleaned++
		}
	}

	nextBatch := 0
	for _, file := range state.Files {
		if file.Status != rawStatusPending {
			continue
		}
		if nextBatch == 0 || file.Batch < nextBatch {
			nextBatch = file.Batch
		}
	}

	fmt.Println("Current queue:")
	fmt.Printf("  Archive RAW dir: %s\n", state.ArchiveRawDir)
	fmt.Printf("  Work dir: %s\n", state.WorkDir)
	fmt.Printf("  Active workspace: %s\n", activeRawWorkspacePath(state.WorkDir))
	fmt.Printf("  Batch size: %d files, %s\n", state.BatchFiles, formatBytes(state.BatchBytes))
	fmt.Printf("  Files: %d total (%d pending, %d staged, %d cleaned)\n", len(state.Files), pending, staged, cleaned)
	if state.ActiveBatch > 0 {
		fmt.Printf("  Active batch: %s\n", rawBatchName(state.ActiveBatch))
	} else {
		fmt.Println("  Active batch: none")
	}
	if nextBatch > 0 {
		fmt.Printf("  Next batch: %s\n", rawBatchName(nextBatch))
	} else {
		fmt.Println("  Next batch: none")
	}
}

func resolveSource(config Config, assumeYes bool) (string, error) {
	if strings.TrimSpace(config.Source) != "" {
		if err := ensureDir(config.Source); err != nil {
			return "", fmt.Errorf("source unavailable: %w", err)
		}
		if config.ConfirmSource && !assumeYes {
			ok, err := promptYesNo(fmt.Sprintf("Use source '%s'?", config.Source), true)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", errors.New("source not confirmed")
			}
		}
		return config.Source, nil
	}

	candidates, err := detectSourceCandidates(config.Dest)
	if err != nil {
		return "", err
	}

	switch len(candidates) {
	case 0:
		return "", errNoCandidates
	case 1:
		candidate := candidates[0]
		if config.ConfirmSource && !assumeYes {
			ok, err := promptYesNo(fmt.Sprintf("Detected source '%s'. Continue?", candidate), true)
			if err != nil {
				return "", err
			}
			if !ok {
				return "", errors.New("source not confirmed")
			}
		}
		return candidate, nil
	default:
		if assumeYes {
			return "", errors.New("multiple source candidates found; set --source or config source in non-interactive mode")
		}
		return promptSelectCandidate(candidates)
	}
}

func detectSourceCandidates(dest string) ([]string, error) {
	volumes := "/Volumes"
	entries, err := os.ReadDir(volumes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read /Volumes: %w", err)
	}

	blocked := map[string]struct{}{
		"Macintosh HD":        {},
		"Macintosh HD - Data": {},
		"Recovery":            {},
		"Update":              {},
		"home":                {},
	}

	destClean := filepath.Clean(dest)
	var out []string

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if _, found := blocked[name]; found {
			continue
		}

		candidate := filepath.Join(volumes, name)
		candidateClean := filepath.Clean(candidate)

		if destClean == candidateClean || strings.HasPrefix(destClean, candidateClean+string(os.PathSeparator)) {
			continue
		}

		if err := ensureDir(candidateClean); err != nil {
			continue
		}

		out = append(out, candidateClean)
	}

	sort.Strings(out)
	return out, nil
}

func promptSelectCandidate(candidates []string) (string, error) {
	reader := bufio.NewReader(os.Stdin)
	fmt.Println("Multiple source candidates found:")
	for i, c := range candidates {
		fmt.Printf("  %d) %s\n", i+1, c)
	}

	for {
		fmt.Print("Select source number: ")
		line, err := reader.ReadString('\n')
		if err != nil {
			return "", fmt.Errorf("read selection: %w", err)
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var idx int
		if _, err := fmt.Sscanf(line, "%d", &idx); err != nil {
			fmt.Println("Invalid selection")
			continue
		}
		if idx < 1 || idx > len(candidates) {
			fmt.Println("Invalid selection")
			continue
		}
		return candidates[idx-1], nil
	}
}

func promptYesNo(prompt string, defaultYes bool) (bool, error) {
	reader := bufio.NewReader(os.Stdin)
	if defaultYes {
		fmt.Printf("%s [Y/n]: ", prompt)
	} else {
		fmt.Printf("%s [y/N]: ", prompt)
	}

	line, err := reader.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read prompt: %w", err)
	}

	line = strings.TrimSpace(strings.ToLower(line))
	if line == "" {
		return defaultYes, nil
	}
	if line == "y" || line == "yes" {
		return true, nil
	}
	if line == "n" || line == "no" {
		return false, nil
	}
	return defaultYes, nil
}

func scanSource(source string, patterns []string, stateRelPath string) ([]FileEntry, error) {
	var out []FileEntry
	err := filepath.WalkDir(source, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		rel, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)

		if rel == "." {
			return nil
		}

		if rel == filepath.ToSlash(stateRelPath) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if isAlwaysIgnoredName(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if shouldIgnore(rel, d.Name(), patterns) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		if d.IsDir() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}

		out = append(out, FileEntry{
			RelPath: rel,
			AbsPath: path,
			Info:    info,
		})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("scan source: %w", err)
	}
	return out, nil
}

func shouldIgnore(relPath string, base string, patterns []string) bool {
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}

		target := base
		if strings.Contains(pattern, "/") {
			target = relPath
		}

		matched, err := filepath.Match(pattern, target)
		if err != nil {
			continue
		}
		if matched {
			return true
		}
	}
	return false
}

func detectMediaType(path string) MediaType {
	ext := strings.ToLower(filepath.Ext(path))
	if _, ok := imageExtensions[ext]; ok {
		return mediaImage
	}
	if _, ok := rawExtensions[ext]; ok {
		return mediaRaw
	}
	if _, ok := videoExtensions[ext]; ok {
		return mediaVideo
	}
	return mediaUnknown
}

func buildMediaDestinationPath(destRoot, importDate, relPath string, mediaType MediaType, used map[string]struct{}) (string, error) {
	base := filepath.Base(relPath)
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)
	if strings.TrimSpace(name) == "" {
		name = "file"
	}

	dirName := "images"
	switch mediaType {
	case mediaVideo:
		dirName = "videos"
	case mediaRaw:
		dirName = "raw"
	}
	dir := filepath.Join(destRoot, dirName, importDate)

	for i := 0; i < 100000; i++ {
		candidateName := base
		if i > 0 {
			candidateName = fmt.Sprintf("%s-%d%s", name, i+1, ext)
		}
		candidate := filepath.Join(dir, candidateName)
		if _, exists := used[candidate]; exists {
			continue
		}
		if _, err := os.Stat(candidate); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("check destination '%s': %w", candidate, err)
		}
		used[candidate] = struct{}{}
		return candidate, nil
	}

	return "", fmt.Errorf("too many naming collisions for '%s'", base)
}

func hasPendingType(pending []PendingCopy, mediaType MediaType) bool {
	for _, p := range pending {
		if p.Type == mediaType {
			return true
		}
	}
	return false
}

func copyFile(src, dst string, modTime time.Time) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}

	_, copyErr := io.Copy(out, in)
	closeErr := out.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}

	if err := os.Chtimes(dst, modTime, modTime); err != nil {
		return err
	}
	return nil
}

func isAlwaysIgnoredName(name string) bool {
	if name == ".DS_Store" {
		return true
	}
	if strings.HasPrefix(name, "._") {
		return true
	}
	return false
}

func absoluteStatePath(source, statePath string) string {
	clean := filepath.Clean(statePath)
	clean = strings.TrimPrefix(clean, string(os.PathSeparator))
	if clean == "" || clean == "." {
		clean = ".sdimport/state.json"
	}
	return filepath.Join(source, clean)
}

func loadState(path string) (State, error) {
	state := State{Files: map[string]FileMeta{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return state, nil
		}
		return state, fmt.Errorf("read state: %w", err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return state, nil
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return state, fmt.Errorf("parse state: %w", err)
	}
	if state.Files == nil {
		state.Files = map[string]FileMeta{}
	}
	return state, nil
}

func saveState(path string, state State) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal state: %w", err)
	}

	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write state: %w", err)
	}
	return nil
}

func detectCardID(source string) string {
	info, err := os.Stat(source)
	if err != nil {
		return filepath.Base(source)
	}

	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("dev-%d-ino-%d", stat.Dev, stat.Ino)
	}

	return filepath.Base(source)
}

func defaultConfig() Config {
	return Config{
		IgnorePatterns: []string{".DS_Store", "._*"},
		ConfirmSource:  true,
		DryRun:         false,
		StatePath:      "/.sdimport/state.json",
	}
}

func applyConfigDefaults(config *Config) {
	defaults := defaultConfig()
	if len(config.IgnorePatterns) == 0 {
		config.IgnorePatterns = append([]string(nil), defaults.IgnorePatterns...)
	}
	if strings.TrimSpace(config.StatePath) == "" {
		config.StatePath = defaults.StatePath
	}
}

func loadConfig() (Config, string, error) {
	path, err := configFilePath()
	if err != nil {
		return Config{}, "", err
	}

	config := defaultConfig()
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return config, path, nil
		}
		return Config{}, "", fmt.Errorf("read config: %w", err)
	}

	if len(strings.TrimSpace(string(data))) == 0 {
		return config, path, nil
	}

	var disk configDisk
	if err := json.Unmarshal(data, &disk); err != nil {
		return Config{}, "", fmt.Errorf("parse config: %w", err)
	}

	if disk.Dest != nil {
		config.Dest = strings.TrimSpace(*disk.Dest)
	}
	if disk.Source != nil {
		config.Source = strings.TrimSpace(*disk.Source)
	}
	if disk.IgnorePatterns != nil {
		config.IgnorePatterns = disk.IgnorePatterns
	}
	if disk.ConfirmSource != nil {
		config.ConfirmSource = *disk.ConfirmSource
	}
	if disk.DryRun != nil {
		config.DryRun = *disk.DryRun
	}
	if disk.StatePath != nil {
		config.StatePath = strings.TrimSpace(*disk.StatePath)
	}

	applyConfigDefaults(&config)
	return config, path, nil
}

func saveConfig(path string, config Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}

	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}

	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
		return fmt.Errorf("write config: %w", err)
	}

	return nil
}

func configFilePath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config dir: %w", err)
	}
	return filepath.Join(dir, "sdsync", "config.json"), nil
}

func printConfig(path string, config Config) {
	fmt.Printf("Config file: %s\n", path)
	fmt.Printf("dest: %s\n", config.Dest)
	fmt.Printf("source: %s\n", config.Source)
	fmt.Printf("confirm_source: %t\n", config.ConfirmSource)
	fmt.Printf("dry_run: %t\n", config.DryRun)
	fmt.Printf("state_path: %s\n", config.StatePath)
	fmt.Printf("ignore_patterns: %s\n", strings.Join(config.IgnorePatterns, ", "))
}

func ensureDir(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("empty path")
	}
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("not a directory: %s", path)
	}
	return nil
}

func runSimulation(dryRun bool, startTime time.Time) error {
	const (
		scannedFiles     = 248
		scannedImages    = 171
		scannedVideos    = 61
		scannedRaw       = 14
		nonMediaSkipped  = 16
		unchangedSkipped = 34
	)

	stopScan := startSpinner("Scanning source")
	time.Sleep(1200 * time.Millisecond)
	stopScan(fmt.Sprintf("Scanned source (%d files found)", scannedFiles))

	toCopy := scannedImages + scannedVideos + scannedRaw - unchangedSkipped
	if toCopy < 0 {
		toCopy = 0
	}
	toCopyImages := scannedImages - 26
	if toCopyImages < 0 {
		toCopyImages = scannedImages
	}
	toCopyRaw := scannedRaw - 4
	if toCopyRaw < 0 {
		toCopyRaw = scannedRaw
	}
	toCopyVideos := toCopy - toCopyImages - toCopyRaw
	if toCopyVideos < 0 {
		toCopyVideos = 0
	}

	bytesTotal := int64(0)
	for i := 0; i < toCopyImages; i++ {
		bytesTotal += int64(2_700_000 + (i%9)*210_000)
	}
	for i := 0; i < toCopyVideos; i++ {
		bytesTotal += int64(18_000_000 + (i%7)*4_800_000)
	}
	for i := 0; i < toCopyRaw; i++ {
		bytesTotal += int64(26_000_000 + (i%8)*3_200_000)
	}

	if !dryRun {
		copyStart := time.Now()
		for i := 0; i < toCopy; i++ {
			time.Sleep(12 * time.Millisecond)
			fmt.Printf("\r%s %d/%d files", renderProgressBar(i+1, toCopy, 24), i+1, toCopy)
		}
		if toCopy > 0 {
			fmt.Println()
		}
		printTransferStats(bytesTotal, time.Since(copyStart), false)
	} else {
		printTransferStats(bytesTotal, 0, true)
	}

	totalSkipped := unchangedSkipped + nonMediaSkipped
	destination := "/Volumes/storage/sd"
	statePath := "/Volumes/EOS_DIGITAL/.sdimport/state.json"

	fmt.Println("Source: SIMULATED:/Volumes/EOS_DIGITAL")
	fmt.Printf("Destination: %s\n", destination)
	fmt.Printf("Scanned files: %d\n", scannedFiles)
	fmt.Printf("Media detected: %d images, %d videos, %d raw\n", scannedImages, scannedVideos, scannedRaw)
	fmt.Printf("Copied: %d (%d images, %d videos, %d raw)\n", toCopy, toCopyImages, toCopyVideos, toCopyRaw)
	fmt.Printf("Skipped: %d (%d unchanged, %d non-media)\n", totalSkipped, unchangedSkipped, nonMediaSkipped)
	fmt.Printf("Elapsed: %s\n", formatDuration(time.Since(startTime)))
	if dryRun {
		fmt.Println("Mode: dry-run (simulation only, no files copied, state not updated)")
	} else {
		fmt.Printf("State updated: %s (simulated)\n", statePath)
	}

	return nil
}

func startSpinner(label string) func(doneMessage string) {
	frames := []rune{'|', '/', '-', '\\'}
	done := make(chan struct{})
	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		ticker := time.NewTicker(120 * time.Millisecond)
		defer ticker.Stop()
		idx := 0
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				fmt.Printf("\r%s... %c", label, frames[idx%len(frames)])
				idx++
			}
		}
	}()

	return func(doneMessage string) {
		close(done)
		<-stopped
		fmt.Printf("\r%-70s\r", "")
		if strings.TrimSpace(doneMessage) != "" {
			fmt.Println(doneMessage)
		}
	}
}

func renderProgressBar(current, total, width int) string {
	if total <= 0 {
		return "[------------------------]"
	}
	if width <= 0 {
		width = 24
	}
	ratio := float64(current) / float64(total)
	if ratio < 0 {
		ratio = 0
	}
	if ratio > 1 {
		ratio = 1
	}
	filled := int(ratio * float64(width))
	if filled > width {
		filled = width
	}
	if filled < 0 {
		filled = 0
	}
	return "[" + strings.Repeat("#", filled) + strings.Repeat("-", width-filled) + "]"
}

func printTransferStats(bytes int64, duration time.Duration, dryRun bool) {
	if dryRun {
		fmt.Printf("Planned transfer size: %s\n", formatBytes(bytes))
		return
	}

	if bytes == 0 {
		fmt.Println("Transfer size: 0 B")
		return
	}

	if duration <= 0 {
		duration = time.Millisecond
	}
	mbPerSecond := (float64(bytes) / (1024.0 * 1024.0)) / duration.Seconds()
	fmt.Printf("Transfer size: %s\n", formatBytes(bytes))
	fmt.Printf("Copy time: %s\n", formatDuration(duration))
	fmt.Printf("Average speed: %.2f MB/s\n", mbPerSecond)
}

func formatBytes(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	value := float64(bytes)
	unitIdx := -1
	for value >= 1024 && unitIdx < len(units)-1 {
		value /= 1024
		unitIdx++
	}
	if unitIdx < 0 {
		return fmt.Sprintf("%d B", bytes)
	}
	return fmt.Sprintf("%.2f %s", value, units[unitIdx])
}

func formatDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(time.Millisecond).String()
	}
	if d < time.Minute {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}

func printRootUsage() {
	fmt.Println("sdsync - SD card import tool")
	fmt.Println()
	fmt.Println("Usage:")
	fmt.Println("  sdsync [run flags]")
	fmt.Println("  sdsync run [flags]")
	fmt.Println("  sdsync config [flags]")
	fmt.Println("  sdsync raw [wizard]")
	fmt.Println()
	printRunUsage()
	fmt.Println()
	printConfigUsage()
	fmt.Println()
	printRawUsage()
}

func printRunUsage() {
	fmt.Println("Run flags:")
	fmt.Println("  --dest <path>             Destination root")
	fmt.Println("  --source <path>           Source mount path")
	fmt.Println("  --confirm-source=<bool>   Confirm source before import")
	fmt.Println("  --yes                     Non-interactive mode (auto-confirm)")
	fmt.Println("  --sim                     Simulate a sync (no filesystem changes)")
	fmt.Println("  --dry-run=<bool>          Scan only, no writes")
	fmt.Println("  --state-path <path>       State file path on card")
	fmt.Println("  --ignore-pattern <glob>   Ignore pattern (repeatable)")
}

func printConfigUsage() {
	fmt.Println("Config flags:")
	fmt.Println("  --dest <path>             Set destination root")
	fmt.Println("  --source <path>           Set fixed source mount path")
	fmt.Println("  --confirm-source=<bool>   Set source confirmation behavior")
	fmt.Println("  --dry-run=<bool>          Set default dry-run behavior")
	fmt.Println("  --state-path <path>       Set state file path on card")
	fmt.Println("  --ignore-pattern <glob>   Set ignore patterns (repeatable)")
	fmt.Println("  --show                    Show effective config")
	fmt.Println("  --reset                   Remove saved config")
}

func printRawUsage() {
	fmt.Println("Raw workflow:")
	fmt.Println("  sdsync raw                Open interactive RAW workflow wizard")
	fmt.Println("  sdsync raw wizard         Open interactive RAW workflow wizard")
}
