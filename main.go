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
	"strings"
	"syscall"
	"time"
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
		".raw":  {},
		".cr2":  {},
		".cr3":  {},
		".nef":  {},
		".arw":  {},
		".dng":  {},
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
)

type PendingCopy struct {
	Entry    FileEntry
	Meta     FileMeta
	DestPath string
	Type     MediaType
}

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

	todayPath := filepath.Join(config.Dest, time.Now().Format(defaultDateFolderFormat))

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
	nonMediaSkipped := 0
	unchangedSkipped := 0
	copiedImages := 0
	copiedVideos := 0

	usedDestPaths := map[string]struct{}{}
	pending := make([]PendingCopy, 0, len(entries))

	for _, entry := range entries {
		scannedFiles++
		mediaType := detectMediaType(entry.RelPath)
		if mediaType == mediaUnknown {
			nonMediaSkipped++
			continue
		}
		if mediaType == mediaImage {
			scannedImages++
		} else {
			scannedVideos++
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

		dst, err := buildMediaDestinationPath(todayPath, entry.RelPath, mediaType, usedDestPaths)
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
			if err := os.MkdirAll(filepath.Join(todayPath, "Images"), 0o755); err != nil {
				return fmt.Errorf("create image folder: %w", err)
			}
		}
		if hasPendingType(pending, mediaVideo) {
			if err := os.MkdirAll(filepath.Join(todayPath, "Videos"), 0o755); err != nil {
				return fmt.Errorf("create video folder: %w", err)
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
			if p.Type == mediaImage {
				copiedImages++
			} else {
				copiedVideos++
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
			if p.Type == mediaImage {
				copiedImages++
			} else {
				copiedVideos++
			}
		}
		printTransferStats(bytesPlanned, 0, true)
	}

	totalCopied := copiedImages + copiedVideos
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
	fmt.Printf("Destination: %s\n", todayPath)
	fmt.Printf("Scanned files: %d\n", scannedFiles)
	fmt.Printf("Media detected: %d images, %d videos\n", scannedImages, scannedVideos)
	fmt.Printf("Copied: %d (%d images, %d videos)\n", totalCopied, copiedImages, copiedVideos)
	fmt.Printf("Skipped: %d (%d unchanged, %d non-media)\n", totalSkipped, unchangedSkipped, nonMediaSkipped)
	fmt.Printf("Elapsed: %s\n", formatDuration(time.Since(startTime)))
	if config.DryRun {
		fmt.Println("Mode: dry-run (no files copied, state not updated)")
	} else {
		fmt.Printf("State updated: %s\n", stateAbsPath)
	}

	return nil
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
	if _, ok := videoExtensions[ext]; ok {
		return mediaVideo
	}
	return mediaUnknown
}

func buildMediaDestinationPath(todayPath, relPath string, mediaType MediaType, used map[string]struct{}) (string, error) {
	base := filepath.Base(relPath)
	ext := filepath.Ext(base)
	name := strings.TrimSuffix(base, ext)
	if strings.TrimSpace(name) == "" {
		name = "file"
	}

	dirName := "Images"
	if mediaType == mediaVideo {
		dirName = "Videos"
	}
	dir := filepath.Join(todayPath, dirName)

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
		nonMediaSkipped  = 16
		unchangedSkipped = 34
	)

	stopScan := startSpinner("Scanning source")
	time.Sleep(1200 * time.Millisecond)
	stopScan(fmt.Sprintf("Scanned source (%d files found)", scannedFiles))

	toCopy := scannedImages + scannedVideos - unchangedSkipped
	if toCopy < 0 {
		toCopy = 0
	}
	toCopyImages := scannedImages - 26
	if toCopyImages < 0 {
		toCopyImages = scannedImages
	}
	toCopyVideos := toCopy - toCopyImages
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
	todayPath := filepath.Join("/Volumes/storage/sd", time.Now().Format(defaultDateFolderFormat))
	statePath := "/Volumes/EOS_DIGITAL/.sdimport/state.json"

	fmt.Println("Source: SIMULATED:/Volumes/EOS_DIGITAL")
	fmt.Printf("Destination: %s\n", todayPath)
	fmt.Printf("Scanned files: %d\n", scannedFiles)
	fmt.Printf("Media detected: %d images, %d videos\n", scannedImages, scannedVideos)
	fmt.Printf("Copied: %d (%d images, %d videos)\n", toCopy, toCopyImages, toCopyVideos)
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
	fmt.Println()
	printRunUsage()
	fmt.Println()
	printConfigUsage()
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
