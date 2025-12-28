package main

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/fhs/gompd/v2/mpd"
	"github.com/spf13/cobra"
)

/*
mpd-meh

- Adds a song sticker meh=1 to meh'd tracks
- Watches MPD "player" idle events and auto-skips meh'd tracks
- When user presses Previous and lands on a meh'd track, it keeps going Previous till a non-meh'd track is found
  (same for Next/track-end -> Next direction)

Important implementation detail:
- Direction inference is based on *queue position* (status["song"]), not songid.
  songid is not ordered and will cause snap backs bugs if used as an ordering key.
- In random mode only, we may use songid equality as a heuristic (e.g. "did we land on MPD's reported nextsongid?"),
  but ordering/direction still comes from status["song"] + elapsed resets + wrap detection.

Config:
- If ~/.config/mpd-meh/config doesn't exist, mpd-meh creates it (key=value).
*/

const (
	defaultHost = "127.0.0.1"
	defaultPort = 6600

	stickerKey   = "mehd"
	stickerValue = "1"

	defaultConfigRel = "mpd-meh/config"
)

type Config struct {
	Addr     string
	Password string

	// bookkeeping / diagnostics only (MPD uses its own mpd.conf for these)
	MPDDBPath     string
	StickerDBPath string
	MPDConfigPath string
	MusicDir      string

	Verbosity int
}

type playerState struct {
	pos     int
	id      string
	elapsed float64
	state   string
	file    string
	random  bool
	nextPos int
	nextID  string
	listLen int
}

type runState struct {
	cfg     Config
	cfgPath string
}

func main() {
	st := &runState{
		cfg:     defaultConfig(),
		cfgPath: defaultConfigPath(),
	}

	root := buildCobraRoot(st)
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func buildCobraRoot(st *runState) *cobra.Command {
	root := &cobra.Command{
		Use:   "mpd-meh",
		Short: "mark tracks with meh sticker and auto-skip them",
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			cfgPath, _ := cmd.Flags().GetString("config")
			if cfgPath == "" {
				cfgPath = defaultConfigPath()
			}
			st.cfgPath = cfgPath

			// Create config if missing
			if !fileExists(cfgPath) {
				if err := writeDefaultConfig(cfgPath); err != nil {
					return fmt.Errorf("failed to create config %s: %w", cfgPath, err)
				}
				fmt.Fprintf(os.Stderr, "mpd-meh: created default config at %s\n", cfgPath)
			}

			// Load config
			cfg := defaultConfig()
			fileCfg, setCfg, err := loadConfigFile(cfgPath)
			if err != nil {
				return fmt.Errorf("failed reading config %s: %w", cfgPath, err)
			}
			mergeConfig(&cfg, fileCfg)

			// Track overrides so MPD config (if provided) is only used as a fallback
			var overrides configSet
			if setCfg.Host {
				overrides.Host = true
			}
			if setCfg.Port {
				overrides.Port = true
			}
			if setCfg.Password {
				overrides.Password = true
			}
			if setCfg.MPDDB {
				overrides.MPDDB = true
			}
			if setCfg.StickerDB {
				overrides.StickerDB = true
			}
			if setCfg.MPDConfig {
				overrides.MPDConfig = true
			}
			if setCfg.MusicDir {
				overrides.MusicDir = true
			}

			// Apply flag overrides
			host, _ := cmd.Flags().GetString("host")
			port, _ := cmd.Flags().GetInt("port")
			pass, _ := cmd.Flags().GetString("password")
			verbose, _ := cmd.Flags().GetBool("verbose")
			veryVerbose, _ := cmd.Flags().GetBool("very-verbose")

			if host != "" {
				cfgHostPortApply(&cfg, host, 0)
				overrides.Host = true
			}
			if port != 0 {
				cfgHostPortApply(&cfg, "", port)
				overrides.Port = true
			}
			if pass != "" {
				cfg.Password = pass
				overrides.Password = true
			}
			if verbose {
				cfg.Verbosity = 1
			}
			if veryVerbose {
				cfg.Verbosity = 2
			}

			if cfg.Addr == "" {
				cfg.Addr = fmt.Sprintf("%s:%d", defaultHost, defaultPort)
			}

			// Optional MPD config fallback
			if cfg.MPDConfigPath == "" {
				if p := defaultMPDConfigPath(); p != "" {
					cfg.MPDConfigPath = p
				}
			}
			if cfg.MPDConfigPath != "" {
				mpdCfg := loadMPDConfig(cfg.MPDConfigPath, cfg.Verbosity >= 2)
				applyMPDConfigFallback(&cfg, mpdCfg, overrides)
			}

			st.cfg = cfg
			return nil
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			return filterPrefix([]string{"meh", "unmeh", "delete", "list", "mark", "now", "doctor", "watch", "completion"}, toComplete),
				cobra.ShellCompDirectiveNoFileComp
		},
	}

	root.PersistentFlags().String("config", st.cfgPath, "config file path")
	root.PersistentFlags().String("host", "", "MPD host")
	root.PersistentFlags().Int("port", 0, "MPD port")
	root.PersistentFlags().String("password", "", "MPD password (optional)")
	root.PersistentFlags().BoolP("verbose", "v", false, "verbose (meh events)")
	root.PersistentFlags().Bool("very-verbose", false, "very verbose (debug)")

	root.AddCommand(cmdDoctor(st))
	root.AddCommand(cmdNow(st))
	root.AddCommand(cmdMeh(st))
	root.AddCommand(cmdUnmeh(st))
	root.AddCommand(cmdDelete(st))
	root.AddCommand(cmdList(st))
	root.AddCommand(cmdMark(st))
	root.AddCommand(cmdWatch(st))
	root.AddCommand(cmdCompletion(st))

	return root
}

func cmdDoctor(st *runState) *cobra.Command {
	return &cobra.Command{
		Use:   "doctor",
		Short: "Check MPD connection + sticker support; print fixes",
		Run: func(cmd *cobra.Command, args []string) {
			doctor(st.cfg, st.cfgPath)
		},
	}
}

func cmdNow(st *runState) *cobra.Command {
	return &cobra.Command{
		Use:   "now",
		Short: "Print current song + meh sticker (debug)",
		Run: func(cmd *cobra.Command, args []string) {
			c := mustDial(st.cfg)
			defer c.Close()
			printNow(c, st.cfg)
		},
	}
}

func cmdMeh(st *runState) *cobra.Command {
	var file string

	mehCmd := &cobra.Command{
		Use:   "meh",
		Short: "Add meh sticker to current song (or a specific URI)",
		Run: func(cmd *cobra.Command, args []string) {
			c := mustDial(st.cfg)
			defer c.Close()
			mustEnsureStickerSupportOnSongs(c, st.cfg, st.cfgPath)

			target := file
			if target == "" {
				target = mustCurrentFile(c)
			}

			must(c.StickerSet(target, stickerKey, stickerValue))
			if st.cfg.Verbosity >= 1 {
				fmt.Printf("meh'd: %s\n", target)
			} else {
				fmt.Println(target)
			}

			// if the user mehs the current playing track, skip forward immediately
			skipMehInDirection(c, st.cfg, +1, st.cfg.Verbosity >= 2)
		},
	}
	mehCmd.Flags().StringVar(&file, "file", "", "URI to mark meh")
	return mehCmd
}

func cmdUnmeh(st *runState) *cobra.Command {
	var file string

	unmehCmd := &cobra.Command{
		Use:   "unmeh",
		Short: "Remove meh sticker from current song (or a specific URI)",
		Run: func(cmd *cobra.Command, args []string) {
			c := mustDial(st.cfg)
			defer c.Close()
			mustEnsureStickerSupportOnSongs(c, st.cfg, st.cfgPath)

			target := file
			if target == "" {
				target = mustCurrentFile(c)
			}

			if hasGlob(target) {
				unmehGlob(c, st.cfg, target)
				return
			}

			must(c.StickerDelete(target, stickerKey))
			if st.cfg.Verbosity >= 1 {
				fmt.Printf("un-meh'd: %s\n", target)
			} else {
				fmt.Println(target)
			}
		},
	}
	unmehCmd.Flags().StringVar(&file, "file", "", "URI to un-meh")
	_ = unmehCmd.RegisterFlagCompletionFunc("file", mehFileCompletionFunc(st))
	return unmehCmd
}

func cmdList(st *runState) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List all meh'd tracks (URIs)",
		Run: func(cmd *cobra.Command, args []string) {
			c := mustDial(st.cfg)
			defer c.Close()
			mustEnsureStickerSupportOnSongs(c, st.cfg, st.cfgPath)

			out := mustListMehAll(c, st.cfg)
			sort.Strings(out)
			for _, u := range out {
				fmt.Println(u)
			}
		},
	}
}

func cmdDelete(st *runState) *cobra.Command {
	var file string

	deleteCmd := &cobra.Command{
		Use:   "delete",
		Short: "Delete meh'd tracks from disk (optionally by URI/glob)",
		Run: func(cmd *cobra.Command, args []string) {
			c := mustDial(st.cfg)
			defer c.Close()
			mustEnsureStickerSupportOnSongs(c, st.cfg, st.cfgPath)

			target := file
			if target == "" {
				uris := mustListMehAll(c, st.cfg)
				if len(uris) == 0 {
					fatal(errors.New("no meh'd tracks to delete"))
				}
				deleteMehURIs(c, st.cfg, uris)
				fmt.Printf("deleted %d track(s)\n", len(uris))
				return
			}

			if hasGlob(target) {
				uris := mustListMehAll(c, st.cfg)
				matches, err := matchGlob(patternInput{pattern: target}, uris)
				if err != nil {
					fatal(fmt.Errorf("invalid glob pattern %q: %w", target, err))
				}
				if len(matches) == 0 {
					fatal(fmt.Errorf("no meh'd tracks match pattern: %s", target))
				}
				deleteMehURIs(c, st.cfg, matches)
				fmt.Printf("deleted %d track(s)\n", len(matches))
				return
			}

			isMeh, err := hasStickerValue(c, target, stickerKey, stickerValue)
			if err != nil {
				fatal(err)
			}
			if !isMeh {
				fatal(fmt.Errorf("track is not meh'd: %s", target))
			}
			deleteMehURIs(c, st.cfg, []string{target})
		},
	}
	deleteCmd.Flags().StringVar(&file, "file", "", "URI or glob to delete")
	_ = deleteCmd.RegisterFlagCompletionFunc("file", mehFileCompletionFunc(st))
	return deleteCmd
}

func cmdMark(st *runState) *cobra.Command {
	root := &cobra.Command{
		Use:   "mark",
		Short: "Bulk mark by querying MPD DB",
		Long: "Bulk mark tracks by querying MPD's database.\n\n" +
			"find is case-sensitive; search is case-insensitive.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return cmd.Help()
		},
	}
	root.AddCommand(cmdMarkMode(st, "search", "Case-insensitive search (MPD search)"))
	root.AddCommand(cmdMarkMode(st, "find", "Case-sensitive search (MPD find)"))
	return root
}

func cmdMarkMode(st *runState, mode, desc string) *cobra.Command {
	return &cobra.Command{
		Use:   mode + " <TAG VALUE ...>",
		Short: desc,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) < 2 {
				return errors.New("mark requires: " + mode + " <TAG VALUE ...>")
			}
			if len(args)%2 != 0 {
				return errors.New("mark pairs must be TAG VALUE ... (even number of args)")
			}
			return nil
		},
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			// args are TAG VALUE pairs. Suggest tags on odd positions.
			if len(args) == 0 || len(args)%2 == 0 {
				return filterPrefix(markTagTypes(st), strings.ToLower(toComplete)), cobra.ShellCompDirectiveNoFileComp
			}
			return nil, cobra.ShellCompDirectiveNoFileComp
		},
		Run: func(cmd *cobra.Command, args []string) {
			runMark(st, mode, args)
		},
	}
}

func runMark(st *runState, mode string, pairs []string) {
	// Normalize tag keys to lower-case ("artist", "album", etc.)
	norm := make([]string, 0, len(pairs))
	for i := 0; i < len(pairs); i += 2 {
		norm = append(norm, strings.ToLower(pairs[i]), pairs[i+1])
	}

	c := mustDial(st.cfg)
	defer c.Close()
	mustEnsureStickerSupportOnSongs(c, st.cfg, st.cfgPath)

	var (
		songs []mpd.Attrs
		err   error
	)
	switch mode {
	case "search":
		songs, err = c.Search(norm...)
	case "find":
		songs, err = c.Find(norm...)
	default:
		fatal(errors.New(`mark mode must be "search" or "find"`))
	}
	must(err)

	count := 0
	for _, s := range songs {
		file := s["file"]
		if file == "" {
			continue
		}
		must(c.StickerSet(file, stickerKey, stickerValue))
		count++
		if st.cfg.Verbosity >= 1 {
			fmt.Printf("meh'd: %s\n", file)
		}
	}
	fmt.Printf("meh'd %d track(s)\n", count)
}

func cmdWatch(st *runState) *cobra.Command {
	return &cobra.Command{
		Use:   "watch",
		Short: "Daemon: whenever a playing song has meh=1, auto-skip",
		Run: func(cmd *cobra.Command, args []string) {
			watch(st.cfg, st.cfgPath)
		},
	}
}

func cmdCompletion(st *runState) *cobra.Command {
	return &cobra.Command{
		Use:   "completion <bash|zsh|fish|powershell>",
		Short: "Generate shell completions",
		ValidArgsFunction: func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
			return filterPrefix([]string{"bash", "zsh", "fish", "powershell"}, toComplete), cobra.ShellCompDirectiveNoFileComp
		},
		Args: cobra.ExactArgs(1),
		Run: func(cmd *cobra.Command, args []string) {
			runCompletionFromCobra(st, args[0])
		},
	}
}

func runCompletionFromCobra(st *runState, shell string) {
	root := buildCobraRoot(&runState{cfg: st.cfg, cfgPath: st.cfgPath})
	root.SilenceUsage = true
	root.SilenceErrors = true

	var err error
	switch shell {
	case "bash":
		err = root.GenBashCompletion(os.Stdout)
	case "zsh":
		err = root.GenZshCompletion(os.Stdout)
	case "fish":
		err = root.GenFishCompletion(os.Stdout, true)
	case "powershell":
		err = root.GenPowerShellCompletionWithDesc(os.Stdout)
	default:
		fmt.Fprintln(os.Stderr, "unknown shell:", shell)
		os.Exit(2)
	}
	if err != nil {
		fatal(err)
	}
}

func mehFileCompletionFunc(st *runState) func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
	return func(cmd *cobra.Command, args []string, toComplete string) ([]string, cobra.ShellCompDirective) {
		c, err := dial(st.cfg)
		if err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}
		defer c.Close()

		if err := ensureStickerSupportOnSongs(c, st.cfg); err != nil {
			return nil, cobra.ShellCompDirectiveNoFileComp
		}

		uris := safeListMeh(c, st.cfg)
		out := make([]string, 0, len(uris))
		for _, u := range uris {
			if toComplete == "" || strings.Contains(strings.ToLower(u), strings.ToLower(toComplete)) {
				out = append(out, u)
			}
		}
		return out, cobra.ShellCompDirectiveNoFileComp
	}
}

func defaultConfig() Config {
	return Config{
		Addr:     fmt.Sprintf("%s:%d", defaultHost, defaultPort),
		Password: "",
	}
}

func cfgHostPortApply(cfg *Config, host string, port int) {
	curHost, curPort := splitHostPortDefault(cfg.Addr, defaultHost, defaultPort)
	if host != "" {
		curHost = host
	}
	if port != 0 {
		curPort = port
	}
	cfg.Addr = fmt.Sprintf("%s:%d", curHost, curPort)
}

func splitHostPortDefault(addr, defHost string, defPort int) (string, int) {
	host := defHost
	port := defPort
	if addr == "" {
		return host, port
	}
	parts := strings.Split(addr, ":")
	if len(parts) == 2 && parts[0] != "" && parts[1] != "" {
		host = parts[0]
		if p, err := strconv.Atoi(parts[1]); err == nil && p > 0 {
			port = p
		}
	}
	return host, port
}

/*
watch() runs an MPD idle watcher ("player" subsystem). On each player change:

  - Read queue position (status["song"]) to infer direction, falling back to
    elapsed time drops (restart-current behavior) to catch "previous".
    newPos < oldPos => user went previous (or wrap)
    newPos > oldPos => next / song ended / play advanced
    elapsed reset with same pos => treat as previous
    otherwise => default next

  - If the current song is meh'd, we issue previous/next in that direction and repeat
    until the current song is not meh.

Key points to avoid snap backs:
  - Use status["song"] (queue position) as the ordering key; never treat songid as ordered.
  - After issuing next/previous, wait until the song actually changes before re-checking.
  - Handle MPD behavior where "previous" can restart the current track:
    if we issue previous and nothing changes, issue previous again once.
*/
func watch(cfg Config, cfgPath string) {
	lf, err := acquireWatchLock(cfgPath)
	if err != nil {
		fatal(err)
	}
	defer lf.close()

	w, err := mpd.NewWatcher("tcp", cfg.Addr, cfg.Password, "player")
	must(err)
	defer w.Close()

	c := mustDial(cfg)
	defer c.Close()

	mustEnsureStickerSupportOnSongs(c, cfg, cfgPath)

	if cfg.Verbosity >= 2 {
		fmt.Println("watching MPD (subsystem: player) ...")
	}

	last := currentState(c) // pos=-1 if unknown
	if cfg.Verbosity >= 2 {
		fmt.Printf("startup state: %s\n", last.debug())
	}

	// on startup, just skip forward if we happen to already be on a meh'd track.
	last = skipMehInDirection(c, cfg, +1, cfg.Verbosity >= 2)
	suppressUntil := time.Now().Add(250 * time.Millisecond)

	for {
		select {
		case err := <-w.Error:
			if err != nil {
				fatal(err)
			}

		case <-w.Event:
			// Let MPD settle currentsong/status after the event
			time.Sleep(30 * time.Millisecond)

			if time.Now().Before(suppressUntil) {
				if cfg.Verbosity >= 2 {
					fmt.Println("suppressing event (just skipped)")
				}
				last = currentState(c)
				continue
			}

			newState := waitForStateChange(c, last, 250*time.Millisecond, 25*time.Millisecond)
			if cfg.Verbosity >= 2 {
				fmt.Printf("raw event state: %s\n", newState.debug())
			}
			announceExternalMehSkip(last, newState, c, cfg)
			dir := inferDir(last, newState)
			if cfg.Verbosity >= 2 {
				fmt.Printf("player event: pos %d -> %d (dir=%s)\n", last.pos, newState.pos, dirName(dir))
			}
			last = skipMehInDirection(c, cfg, dir, cfg.Verbosity >= 2)
			drainWatcherEvents(w)
			last = currentState(c)
			suppressUntil = time.Now().Add(300 * time.Millisecond)
		}
	}
}

type lockHandle struct {
	f *os.File
}

func (l *lockHandle) close() {
	if l == nil || l.f == nil {
		return
	}
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

func acquireWatchLock(cfgPath string) (*lockHandle, error) {
	dir := filepath.Dir(cfgPath)
	lockPath := filepath.Join(dir, "watch.lock")
	if err := ensureParentDir(lockPath); err != nil {
		return nil, fmt.Errorf("lock setup failed: %w", err)
	}

	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("lock open failed: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("another mpd-meh watch is already running (lock %s)", lockPath)
	}
	if _, err := f.WriteAt([]byte(fmt.Sprintf("%d\n", os.Getpid())), 0); err != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("lock write failed: %w", err)
	}
	return &lockHandle{f: f}, nil
}

func dirName(dir int) string {
	if dir < 0 {
		return "previous"
	}
	return "next"
}

// announceExternalMehSkip logs when the previously playing track was meh'd and
// the transition to the new track already happened (e.g., via `mpd-meh meh`
// command) before the watcher had a chance to skip it itself.
func announceExternalMehSkip(prev, cur playerState, c *mpd.Client, cfg Config) {
	if cfg.Verbosity < 1 {
		return
	}
	if prev.file == "" || cur.file == "" || prev.file == cur.file || prev.state != "play" {
		return
	}
	isMeh, err := hasStickerValue(c, prev.file, stickerKey, stickerValue)
	if err != nil {
		fatal(err)
	}
	if isMeh {
		fmt.Printf("currently playing track meh'd and skipped: %s -> %s\n", prev.file, cur.file)
	}
}

// drainWatcherEvents clears any pending watcher events/errors.
func drainWatcherEvents(w *mpd.Watcher) {
	for {
		select {
		case err := <-w.Error:
			if err != nil {
				fatal(err)
			}
		case <-w.Event:
			// keep draining
		default:
			return
		}
	}
}

func currentState(c *mpd.Client) playerState {
	st, err := c.Status()
	if err != nil {
		return playerState{pos: -1, elapsed: -1, state: "", file: "", random: false}
	}
	song, _ := c.CurrentSong()
	state := playerStateFromStatus(st)
	state.file = song["file"]

	// NOTE: id is songid (unordered). We only use it for equality/heuristics (mostly in random mode),
	// never as an ordering key.
	state.id = firstNonEmpty(song["Id"], song["id"])
	return state
}

func inferDir(old, cur playerState) int {
	// If we know what MPD thought the "next" song would be, prefer that to
	// positions when deciding direction (especially in random mode, where
	// positions jump).
	if old.nextID != "" && cur.id != "" && cur.id == old.nextID {
		return +1
	}
	if old.random && old.nextID != "" && cur.id != "" && cur.id != old.nextID && cur.id != old.id {
		return -1
	}

	// Detect wrap-around when going previous from position 0 -> last track.
	if old.listLen > 0 && old.listLen == cur.listLen && old.pos >= 0 && cur.pos >= 0 {
		lastIdx := old.listLen - 1
		if old.pos == 0 && cur.pos == lastIdx {
			return -1
		}
		if old.pos == lastIdx && cur.pos == 0 {
			return +1
		}
	}

	// Default to "next" (song ended / next / random jump)
	if old.pos >= 0 && cur.pos >= 0 {
		if cur.pos < old.pos {
			return -1
		}
		if cur.pos > old.pos {
			return +1
		}
	}
	// If position stayed the same but elapsed dropped back to (near) zero,
	// MPD likely restarted the track due to a Previous command.
	if old.pos >= 0 && cur.pos == old.pos && old.elapsed >= 0 && cur.elapsed >= 0 {
		if cur.elapsed < 1 && cur.elapsed+1 < old.elapsed {
			return -1
		}
	}
	if old.file != "" && cur.file != "" && old.file != cur.file && cur.pos == old.pos {
		// Same queue position but different file (rare): assume previous if elapsed reset
		if cur.elapsed < 1 && cur.elapsed+1 < old.elapsed {
			return -1
		}
	}
	return +1
}

// skipMehInDirection jumps directly to the next non-meh track in the given
// direction using playlist positions (Play), avoiding repeated next/previous
// loops that can bounce on MPD quirks.
func skipMehInDirection(c *mpd.Client, cfg Config, dir int, verbose bool) playerState {
	const (
		changeTimeout = 900 * time.Millisecond
		pollInterval  = 25 * time.Millisecond
		maxHops       = 50
	)

	info := cfg.Verbosity >= 1

	for hops := 0; hops < maxHops; hops++ {
		state := currentState(c)
		if state.state != "play" || state.file == "" {
			return state
		}

		if state.random {
			return skipMehRandom(c, cfg, dir, verbose, changeTimeout, pollInterval)
		}

		if dir == 0 {
			dir = +1
		}

		isMeh, err := hasStickerValue(c, state.file, stickerKey, stickerValue)
		if err != nil {
			fatal(err)
		}
		if !isMeh {
			if verbose {
				fmt.Printf("not meh: pos=%d -> staying\n", state.pos)
			}
			return state
		}
		if info && state.file != "" {
			fmt.Printf("skipping meh'd track: %s (%s)\n", state.file, dirName(dir))
		}

		playlist, err := c.PlaylistInfo(-1, -1)
		must(err)

		curPos := state.pos
		if curPos < 0 || curPos >= len(playlist) {
			if verbose {
				fmt.Println("warning: current position unknown; cannot skip")
			}
			return state
		}

		if verbose {
			fmt.Printf("skip start: pos=%d songid=%s dir=%s random=%v playlistLen=%d hop=%d\n",
				state.pos, currentSongID(c), dirName(dir), state.random, len(playlist), hops+1)
		}

		target, targetID, probes := findNextNonMeh(c, cfg, playlist, curPos, dir, state.random, verbose)
		_ = targetID

		if target == -1 {
			if verbose {
				fmt.Println("warning: no non-meh track found in that direction")
			}
			return state
		}

		if verbose {
			fmt.Printf("meh'd: pos=%d -> jumping %s to pos %d id=%s wrap=%v probes=%d\n",
				state.pos, dirName(dir), target, targetID, state.random, probes)
		}

		beforeFile := state.file
		beforePos := state.pos

		// core invariant: jump by playlist position (ordered), not by songid (unordered).
		if verbose {
			fmt.Printf("issuing Play to pos=%d (from pos=%d)\n", target, beforePos)
		}
		must(c.Play(target))

		changed := waitForSongChange(c, beforeFile, beforePos, changeTimeout, pollInterval)
		after := currentState(c)
		afterID := currentSongID(c)
		if verbose {
			fmt.Printf("play issued; changed=%v now pos=%d songid=%s random=%v\n", changed, after.pos, afterID, after.random)
		}
		if !changed {
			return after
		}
		// loop continues to re-evaluate if we still land on a meh track
	}

	if verbose {
		fmt.Println("warning: exceeded max meh-skip hops")
	}
	return currentState(c)
}

// skipMehRandom issues next/previous hops in random mode; direction is best-effort.
func skipMehRandom(c *mpd.Client, cfg Config, dir int, verbose bool, changeTimeout, pollInterval time.Duration) playerState {
	if dir == 0 {
		dir = +1
	}

	const maxHops = 50
	visited := make(map[string]bool)
	info := cfg.Verbosity >= 1

	for hop := 1; hop <= maxHops; hop++ {
		state := currentState(c)
		if state.state != "play" || state.file == "" {
			return state
		}

		isMeh, err := hasStickerValue(c, state.file, stickerKey, stickerValue)
		if err != nil {
			fatal(err)
		}
		if !isMeh {
			if verbose {
				fmt.Printf("not meh (random): pos=%d -> stopping\n", state.pos)
			}
			return state
		}
		if info && state.file != "" {
			fmt.Printf("skipping meh'd track: %s (%s)\n", state.file, dirName(dir))
		}

		key := state.id
		if key == "" {
			key = fmt.Sprintf("%d|%s", state.pos, state.file)
		}
		if visited[key] {
			if verbose {
				fmt.Printf("loop detected (random) at pos=%d; stopping\n", state.pos)
			}
			return state
		}
		visited[key] = true

		if verbose {
			fmt.Printf("meh'd (random): pos=%d -> issuing %s (hop %d)\n", state.pos, dirName(dir), hop)
		}

		beforePos := state.pos
		beforeFile := state.file
		if dir < 0 {
			must(c.Previous())
		} else {
			must(c.Next())
		}

		changed := waitForSongChange(c, beforeFile, beforePos, changeTimeout, pollInterval)
		if verbose {
			after := currentState(c)
			fmt.Printf("command result (random): changed=%v now pos=%d id=%s\n", changed, after.pos, after.id)
		}
		if !changed {
			if verbose {
				fmt.Println("no change after skip command in random; stopping")
			}
			return currentState(c)
		}
	}

	if verbose {
		fmt.Println("warning: exceeded max meh-skip hops in random mode")
	}
	return currentState(c)
}

// findNextNonMeh scans the playlist in the given direction starting after curPos.
// If wrap is true, it wraps around once to search the whole queue.
// Returns targetPos, targetID, and number of probes.
func findNextNonMeh(c *mpd.Client, cfg Config, playlist []mpd.Attrs, curPos, dir int, wrap bool, verbose bool) (int, string, int) {
	if dir == 0 {
		dir = +1
	}
	if dir < 0 {
		dir = -1
	}

	n := len(playlist)
	maxProbes := n
	probes := 0
	pos := curPos
	wrapped := false
	var firstNonWrapPos = -1

	for probes < maxProbes {
		pos += dir
		if pos < 0 || pos >= n {
			if !wrap || wrapped {
				break
			}
			// wrap around once
			if dir > 0 {
				pos = 0
			} else {
				pos = n - 1
			}
			wrapped = true
			if verbose {
				fmt.Printf("  wrap to pos=%d (first nonwrap pos=%d)\n", pos, firstNonWrapPos)
			}
			continue
		}
		if firstNonWrapPos == -1 {
			firstNonWrapPos = pos
		}

		file := playlist[pos]["file"]
		if file == "" {
			probes++
			continue
		}
		if verbose {
			fmt.Printf("  probe pos=%d id=%s\n", pos, firstNonEmpty(playlist[pos]["Id"], playlist[pos]["id"]))
		}
		isMeh, err := hasStickerValue(c, file, stickerKey, stickerValue)
		if err != nil {
			fatal(err)
		}
		probes++
		if !isMeh {
			return pos, firstNonEmpty(playlist[pos]["Id"], playlist[pos]["id"]), probes
		}
	}

	return -1, "", probes
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func playerStateFromStatus(st mpd.Attrs) playerState {
	return playerState{
		pos:     posFromStatus(st),
		id:      firstNonEmpty(st["songid"], st["Id"], st["id"]),
		elapsed: elapsedFromStatus(st),
		state:   strings.ToLower(st["state"]),
		random:  randomFromStatus(st),
		nextPos: nextPosFromStatus(st),
		nextID:  firstNonEmpty(st["nextsongid"], st["nextId"], st["nextid"]),
		listLen: playlistLenFromStatus(st),
	}
}

func posFromStatus(st mpd.Attrs) int {
	raw := st["song"]
	if raw == "" {
		return -1
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return -1
	}
	return n
}

func elapsedFromStatus(st mpd.Attrs) float64 {
	raw := st["elapsed"]
	if raw == "" {
		return -1
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return -1
	}
	return f
}

func randomFromStatus(st mpd.Attrs) bool {
	return strings.TrimSpace(st["random"]) == "1"
}

func nextPosFromStatus(st mpd.Attrs) int {
	raw := st["nextsong"]
	if raw == "" {
		return -1
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return -1
	}
	return n
}

func playlistLenFromStatus(st mpd.Attrs) int {
	raw := st["playlistlength"]
	if raw == "" {
		return -1
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func waitForSongChange(c *mpd.Client, beforeFile string, beforePos int, timeout, poll time.Duration) bool {
	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		st, err := c.Status()
		if err == nil {
			nowPos := posFromStatus(st)
			if beforePos >= 0 && nowPos >= 0 && nowPos != beforePos {
				return true
			}
		}

		song, err := c.CurrentSong()
		if err == nil {
			nowFile := song["file"]
			if nowFile != "" && nowFile != beforeFile {
				return true
			}
		}

		time.Sleep(poll)
	}
	return false
}

// waitForStateChange waits for the player state to differ meaningfully from prev.
func waitForStateChange(c *mpd.Client, prev playerState, timeout, poll time.Duration) playerState {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		cur := currentState(c)
		if stateChanged(prev, cur) {
			return cur
		}
		time.Sleep(poll)
	}
	return currentState(c)
}

func stateChanged(a, b playerState) bool {
	if a.pos >= 0 && b.pos >= 0 && a.pos != b.pos {
		return true
	}
	if a.id != "" && b.id != "" && a.id != b.id {
		return true
	}
	if a.file != "" && b.file != "" && a.file != b.file {
		return true
	}
	if a.state != "" && b.state != "" && a.state != b.state {
		return true
	}
	if a.elapsed >= 0 && b.elapsed >= 0 && absFloat(a.elapsed-b.elapsed) > 1.5 {
		return true
	}
	return false
}

func absFloat(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

func (s playerState) debug() string {
	return fmt.Sprintf("pos=%d id=%s nextPos=%d nextID=%s elapsed=%.2f state=%s random=%v listLen=%d file=%s",
		s.pos, s.id, s.nextPos, s.nextID, s.elapsed, s.state, s.random, s.listLen, s.file)
}

func currentSongID(c *mpd.Client) string {
	song, err := c.CurrentSong()
	if err != nil {
		return ""
	}
	return firstNonEmpty(song["Id"], song["id"])
}

func isSingleOn(c *mpd.Client) bool {
	st, err := c.Status()
	if err != nil {
		return false
	}
	return strings.TrimSpace(st["single"]) == "1"
}

func hasStickerValue(c *mpd.Client, file, key, want string) (bool, error) {
	stk, err := c.StickerGet(file, key)
	if err != nil {
		if isNoExist(err) {
			return false, nil
		}
		if looksLikeStickerDisabled(err) {
			return false, stickerDisabledError(Config{StickerDBPath: ""}, "", err)
		}
		return false, err
	}
	return stk != nil && stk.Value == want, nil
}

func mustListMehAll(c *mpd.Client, cfg Config) []string {
	// Full-library scan: root dir is the empty string.
	uris, stickers, err := c.StickerFind("", stickerKey)
	must(err)

	out := make([]string, 0, len(uris))
	for i := range uris {
		if i < len(stickers) && stickers[i].Value == stickerValue {
			out = append(out, uris[i])
		}
	}
	return out
}

func printNow(c *mpd.Client, cfg Config) {
	song, err := c.CurrentSong()
	must(err)
	file := song["file"]
	if file == "" {
		fmt.Println("no current song")
		return
	}
	fmt.Printf("file: %s\n", file)

	stk, err := c.StickerGet(file, stickerKey)
	if err != nil {
		if isNoExist(err) {
			fmt.Printf("%s: (none)\n", stickerKey)
			return
		}
		fatal(err)
	}
	if stk == nil {
		fmt.Printf("%s: (none)\n", stickerKey)
		return
	}
	fmt.Printf("%s: %s\n", stickerKey, stk.Value)
}

func dial(cfg Config) (*mpd.Client, error) {
	if cfg.Password != "" {
		return mpd.DialAuthenticated("tcp", cfg.Addr, cfg.Password)
	}
	return mpd.Dial("tcp", cfg.Addr)
}

func mustDial(cfg Config) *mpd.Client {
	c, err := dial(cfg)
	must(err)
	return c
}

func mustCurrentFile(c *mpd.Client) string {
	song, err := c.CurrentSong()
	must(err)
	file := song["file"]
	if file == "" {
		fatal(errors.New("no current song (nothing playing?)"))
	}
	return file
}

func isNoExist(err error) bool {
	var e mpd.Error
	if errors.As(err, &e) {
		return e.Code == mpd.ErrorNoExist
	}
	return false
}

func looksLikeStickerDisabled(err error) bool {
	msg := strings.ToLower(err.Error())
	return (strings.Contains(msg, "unknown command") && strings.Contains(msg, "sticker")) ||
		(strings.Contains(msg, "sticker") && strings.Contains(msg, "disabled")) ||
		(strings.Contains(msg, "sticker") && strings.Contains(msg, "not enabled"))
}

func mustEnsureStickerSupportOnSongs(c *mpd.Client, cfg Config, cfgPath string) {
	if err := ensureStickerSupportOnSongs(c, cfg); err != nil {
		fatal(err)
	}
}

func hasGlob(s string) bool {
	return strings.ContainsAny(s, "*?")
}

func globMatch(pattern, s string) (bool, error) {
	re, err := regexp.Compile(globToRegex(pattern))
	if err != nil {
		return false, err
	}
	return re.MatchString(s), nil
}

type patternInput struct {
	pattern string
}

func matchGlob(input patternInput, uris []string) ([]string, error) {
	matches := make([]string, 0, len(uris))
	for _, u := range uris {
		ok, err := globMatch(input.pattern, u)
		if err != nil {
			return nil, err
		}
		if ok {
			matches = append(matches, u)
		}
	}
	return matches, nil
}

func globToRegex(pattern string) string {
	var b strings.Builder
	b.Grow(len(pattern) + 8)
	b.WriteString("^")
	escaped := false
	for i := 0; i < len(pattern); i++ {
		ch := pattern[i]
		if escaped {
			b.WriteString(regexp.QuoteMeta(string(ch)))
			escaped = false
			continue
		}
		switch ch {
		case '\\':
			escaped = true
		case '*':
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		default:
			b.WriteString(regexp.QuoteMeta(string(ch)))
		}
	}
	if escaped {
		b.WriteString(regexp.QuoteMeta(`\`))
	}
	b.WriteString("$")
	return b.String()
}

func unmehGlob(c *mpd.Client, cfg Config, pattern string) {
	uris := mustListMehAll(c, cfg)
	matches, err := matchGlob(patternInput{pattern: pattern}, uris)
	if err != nil {
		fatal(fmt.Errorf("invalid glob pattern %q: %w", pattern, err))
	}

	if len(matches) == 0 {
		fatal(fmt.Errorf("no meh'd tracks match pattern: %s", pattern))
	}

	for _, u := range matches {
		must(c.StickerDelete(u, stickerKey))
		if cfg.Verbosity >= 1 {
			fmt.Printf("un-meh'd: %s\n", u)
		} else {
			fmt.Println(u)
		}
	}
}

func deleteMehURIs(c *mpd.Client, cfg Config, uris []string) {
	for _, u := range uris {
		path, err := resolveMPDFile(cfg, u)
		if err != nil {
			fatal(err)
		}
		must(c.StickerDelete(u, stickerKey))
		if err := os.Remove(path); err != nil {
			fatal(fmt.Errorf("delete failed for %s: %w", path, err))
		}
		if cfg.Verbosity >= 1 {
			fmt.Printf("deleted: %s\n", u)
		} else {
			fmt.Println(u)
		}
	}
}

func resolveMPDFile(cfg Config, uri string) (string, error) {
	if filepath.IsAbs(uri) {
		return uri, nil
	}
	if cfg.MusicDir == "" {
		return "", errors.New("music_directory is not configured (set in mpd-meh config or mpd.conf)")
	}
	return filepath.Join(cfg.MusicDir, filepath.FromSlash(uri)), nil
}

func ensureStickerSupportOnSongs(c *mpd.Client, cfg Config) error {
	// If something is playing, do a set/get/delete probe on that song.
	// If nothing is playing, at least ensure StickerFind works (capability check).
	song, err := c.CurrentSong()
	if err != nil {
		return err
	}
	file := song["file"]
	if file == "" {
		_, _, err := c.StickerFind("", stickerKey)
		if err == nil {
			return nil
		}
		if looksLikeStickerDisabled(err) {
			return stickerDisabledError(cfg, "", err)
		}
		return err
	}

	probeKey := "__mpd_meh_probe"
	probeVal := fmt.Sprintf("%d", time.Now().UnixNano())

	if err := c.StickerSet(file, probeKey, probeVal); err != nil {
		if looksLikeStickerDisabled(err) {
			return stickerDisabledError(cfg, "", err)
		}
		return err
	}
	got, err := c.StickerGet(file, probeKey)
	if err != nil {
		return err
	}
	_ = c.StickerDelete(file, probeKey)

	if got == nil || got.Value != probeVal {
		return errors.New("sticker probe failed: set/get mismatch on current song")
	}
	return nil
}

func stickerDisabledError(cfg Config, cfgPath string, cause error) error {
	var b strings.Builder
	b.WriteString("MPD sticker subsystem appears to be disabled or not configured.\n")
	b.WriteString("mpd-meh relies on MPD's 'sticker' commands.\n\n")

	if cfg.StickerDBPath != "" {
		b.WriteString("You configured sticker_db_path=" + cfg.StickerDBPath + "\n")
		b.WriteString("Add (or match) this in your mpd.conf:\n\n")
		b.WriteString(`  sticker_file "` + cfg.StickerDBPath + `"` + "\n\n")
	} else {
		b.WriteString("Fix: add a sticker_file to your mpd.conf, e.g.:\n\n")
		b.WriteString(`  sticker_file "/var/lib/mpd/sticker.sql"` + "\n\n")
	}

	b.WriteString("Then restart MPD.\n")
	if cfgPath != "" {
		b.WriteString("\n(Your mpd-meh config file: " + cfgPath + ")\n")
	}
	b.WriteString("\nUnderlying error: " + cause.Error())
	return errors.New(b.String())
}

func doctor(cfg Config, cfgPath string) {
	fmt.Printf("mpd-meh doctor\n\n")
	fmt.Printf("Config file: %s\n", cfgPath)
	fmt.Printf("MPD addr:    %s\n", cfg.Addr)
	if cfg.MPDDBPath != "" {
		fmt.Printf("MPD DB path: %s (%s)\n", cfg.MPDDBPath, yesno(fileExists(cfg.MPDDBPath)))
	}
	if cfg.StickerDBPath != "" {
		fmt.Printf("Sticker DB:  %s (%s)\n", cfg.StickerDBPath, yesno(fileExists(cfg.StickerDBPath)))
	}
	if cfg.MusicDir != "" {
		fmt.Printf("Music dir:   %s (%s)\n", cfg.MusicDir, yesno(fileExists(cfg.MusicDir)))
	}
	fmt.Println()

	c, err := dial(cfg)
	if err != nil {
		fmt.Printf("MPD connection: FAIL (%v)\n", err)
		fmt.Println("\nFix: check host/port/password and MPD is running.")
		return
	}
	defer c.Close()
	fmt.Printf("MPD connection: OK\n")

	if err := ensureStickerSupportOnSongs(c, cfg); err != nil {
		fmt.Printf("Sticker support: FAIL\n\n%v\n", err)
		return
	}
	fmt.Printf("Sticker support: OK\n")
}

func yesno(b bool) string {
	if b {
		return "exists"
	}
	return "missing"
}

func must(err error) {
	if err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "mpd-meh:", err)
	os.Exit(1)
}

// config file (simple key=value)

func defaultConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".config", defaultConfigRel)
	}
	return filepath.Join(home, ".config", defaultConfigRel)
}

func defaultMPDConfigPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(home, ".config", "mpd", "mpd.conf")
	if fileExists(path) {
		return path
	}
	return ""
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func ensureParentDir(path string) error {
	return os.MkdirAll(filepath.Dir(path), 0o755)
}

func writeDefaultConfig(path string) error {
	if err := ensureParentDir(path); err != nil {
		return err
	}
	if fileExists(path) {
		return nil
	}

	const tmpl = `host=127.0.0.1
port=6600
password=

# paths (optional)
mpd_db_path=
sticker_db_path=
mpd_config=
music_directory=
`
	return os.WriteFile(path, []byte(tmpl), 0o644)
}

type configSet struct {
	Host      bool
	Port      bool
	Password  bool
	MPDDB     bool
	StickerDB bool
	MPDConfig bool
	MusicDir  bool
}

func loadConfigFile(path string) (Config, configSet, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, configSet{}, err
	}
	defer f.Close()

	cfg := Config{}
	var set configSet
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)

		switch strings.ToLower(k) {
		case "host":
			h, p := splitHostPortDefault(cfg.Addr, defaultHost, defaultPort)
			h = v
			cfg.Addr = fmt.Sprintf("%s:%d", h, p)
			set.Host = true

		case "port":
			p, err := strconv.Atoi(v)
			if err != nil || p <= 0 {
				return Config{}, configSet{}, fmt.Errorf("invalid port: %q", v)
			}
			h, _ := splitHostPortDefault(cfg.Addr, defaultHost, defaultPort)
			cfg.Addr = fmt.Sprintf("%s:%d", h, p)
			set.Port = true

		case "password":
			cfg.Password = v
			set.Password = true

		case "mpd_db_path":
			if v != "" {
				cfg.MPDDBPath = v
				set.MPDDB = true
			}
		case "sticker_db_path":
			if v != "" {
				cfg.StickerDBPath = v
				set.StickerDB = true
			}
		case "mpd_config":
			if v != "" {
				cfg.MPDConfigPath = v
				set.MPDConfig = true
			}
		case "music_directory", "music_dir":
			if v != "" {
				cfg.MusicDir = v
				set.MusicDir = true
			}
		}
	}
	if err := sc.Err(); err != nil {
		return Config{}, configSet{}, err
	}
	return cfg, set, nil
}

func mergeConfig(dst *Config, src Config) {
	if src.Addr != "" {
		dst.Addr = src.Addr
	}
	if src.Password != "" {
		dst.Password = src.Password
	}
	if src.MPDDBPath != "" {
		dst.MPDDBPath = src.MPDDBPath
	}
	if src.StickerDBPath != "" {
		dst.StickerDBPath = src.StickerDBPath
	}
	if src.MPDConfigPath != "" {
		dst.MPDConfigPath = src.MPDConfigPath
	}
	if src.MusicDir != "" {
		dst.MusicDir = src.MusicDir
	}
}

type mpdConfigVals struct {
	Host        string
	Port        int
	Password    string
	DBPath      string
	StickerPath string
	MusicDir    string
}

func loadMPDConfig(path string, verbose bool) mpdConfigVals {
	f, err := os.Open(path)
	if err != nil {
		if verbose {
			fmt.Printf("warning: failed to read mpd_config %s: %v\n", path, err)
		}
		return mpdConfigVals{}
	}
	defer f.Close()

	var out mpdConfigVals
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.ToLower(fields[0])
		val := strings.Trim(strings.Join(fields[1:], " "), "\"")
		switch key {
		case "db_file":
			out.DBPath = val
		case "sticker_file":
			out.StickerPath = val
		case "bind_to_address":
			out.Host = val
		case "port":
			if p, err := strconv.Atoi(val); err == nil && p > 0 {
				out.Port = p
			}
		case "password":
			out.Password = val
		case "music_directory":
			out.MusicDir = val
		}
	}
	if err := sc.Err(); err != nil && verbose {
		fmt.Printf("warning: failed scanning mpd_config %s: %v\n", path, err)
	}
	return out
}

func applyMPDConfigFallback(cfg *Config, mpdCfg mpdConfigVals, overrides configSet) {
	if !overrides.Host && mpdCfg.Host != "" {
		cfgHostPortApply(cfg, mpdCfg.Host, 0)
	}
	if !overrides.Port && mpdCfg.Port > 0 {
		cfgHostPortApply(cfg, "", mpdCfg.Port)
	}
	if !overrides.Password && mpdCfg.Password != "" {
		cfg.Password = mpdCfg.Password
	}
	if !overrides.MPDDB && mpdCfg.DBPath != "" {
		cfg.MPDDBPath = mpdCfg.DBPath
	}
	if !overrides.StickerDB && mpdCfg.StickerPath != "" {
		cfg.StickerDBPath = mpdCfg.StickerPath
	}
	if !overrides.MusicDir && mpdCfg.MusicDir != "" {
		cfg.MusicDir = mpdCfg.MusicDir
	}
}

// completion helpers

func safeListMeh(c *mpd.Client, cfg Config) []string {
	uris, stickers, err := c.StickerFind("", stickerKey)
	if err != nil {
		return nil
	}
	out := make([]string, 0, len(uris))
	for i := range uris {
		if i < len(stickers) && stickers[i].Value == stickerValue {
			out = append(out, uris[i])
		}
	}
	return out
}

func filterPrefix(options []string, prefix string) []string {
	if prefix == "" {
		return options
	}
	out := make([]string, 0, len(options))
	for _, o := range options {
		if strings.HasPrefix(o, prefix) {
			out = append(out, o)
		}
	}
	return out
}

func markTagTypes(st *runState) []string {
	tags := append([]string{}, markTagTypeFallbacks...)
	tags = append(tags, markTagTypeExtras...)

	c, err := dial(st.cfg)
	if err == nil {
		defer c.Close()
		if remote, err := fetchTagTypes(c); err == nil {
			tags = append(tags, remote...)
		}
	}
	return dedupeStrings(tags)
}

func fetchTagTypes(c *mpd.Client) ([]string, error) {
	out, err := c.Command("tagtypes").Strings("tagtype")
	if err != nil {
		return nil, err
	}
	tags := make([]string, 0, len(out))
	for _, t := range out {
		t = strings.ToLower(strings.TrimSpace(t))
		if t != "" {
			tags = append(tags, t)
		}
	}
	return dedupeStrings(tags), nil
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, v := range in {
		v = strings.ToLower(strings.TrimSpace(v))
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

var markTagTypeFallbacks = []string{
	"artist",
	"artistsort",
	"album",
	"albumsort",
	"albumartist",
	"albumartistsort",
	"title",
	"titlesort",
	"track",
	"name",
	"genre",
	"date",
	"originaldate",
	"composer",
	"performer",
	"conductor",
	"work",
	"movement",
	"movementnumber",
	"showmovement",
	"disc",
	"label",
	"location",
	"ensemble",
	"mood",
	"comment",
	"grouping",
}

var markTagTypeExtras = []string{
	"any",
	"file",
	"base",
	"modified-since",
	"added-since",
	"audioformat",
	"prio",
}
