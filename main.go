package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"gopkg.in/yaml.v3"
)

type config struct {
	Interval time.Duration `yaml:"interval"`
	Jobs     []jobConfig   `yaml:"jobs"`
}

type jobConfig struct {
	Program  string        `yaml:"program"`
	LogFiles []string      `yaml:"log_files"`
	Idle     time.Duration `yaml:"idle"`
}

func main() {
	var (
		daemonMode bool
		configPath string
	)

	fs := flag.NewFlagSet(os.Args[0], flag.ExitOnError)
	fs.StringVar(&configPath, "config", "", "path to YAML config file (also -c)")
	fs.BoolVar(&daemonMode, "daemon", false, "run in background (also -d)")

	if err := fs.Parse(normalizeArgs(os.Args[1:])); err != nil {
		log.Fatalf("parse flags: %v", err)
	}

	if configPath == "" {
		fs.Usage()
		os.Exit(1)
	}

	cfg, err := loadConfig(configPath)
	if err != nil {
		log.Fatalf("加载配置文件失败: %v", err)
	}

	cfg = applyDefaults(cfg)
	if err := validateConfig(cfg); err != nil {
		log.Fatalf("配置校验失败: %v", err)
	}

	if daemonMode && os.Getenv("LOGMON_DAEMONIZED") != "1" {
		if err := daemonize(fs.Args()); err != nil {
			log.Fatalf("failed to daemonize: %v", err)
		}
		return
	}

	log.Printf("Starting watcher for %d job(s), interval: %s", len(cfg.Jobs), cfg.Interval)

	if err := monitorAll(cfg); err != nil {
		log.Fatalf("monitoring failed: %v", err)
	}
}

func loadConfig(path string) (config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config{}, fmt.Errorf("read config: %w", err)
	}

	var cfg config
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return config{}, fmt.Errorf("unmarshal yaml: %w", err)
	}
	return cfg, nil
}

func applyDefaults(cfg config) config {
	if cfg.Interval <= 0 {
		cfg.Interval = 2 * time.Second
	}

	for i := range cfg.Jobs {
		job := &cfg.Jobs[i]
		if job.Idle <= 0 {
			job.Idle = 30 * time.Minute
		}
	}
	return cfg
}

func validateConfig(cfg config) error {
	if len(cfg.Jobs) == 0 {
		return errors.New("jobs 为空")
	}
	for i, job := range cfg.Jobs {
		if job.Program == "" {
			return fmt.Errorf("job #%d program 为空", i+1)
		}
		if len(job.LogFiles) == 0 {
			return fmt.Errorf("job #%d log_files 为空", i+1)
		}
	}
	return nil
}

type watcher struct {
	path        string
	offset      int64
	lastLogTime time.Time
	file        *os.File
	reader      *bufio.Reader
}

type jobRuntime struct {
	config   jobConfig
	watchers []*watcher
}

func monitorAll(cfg config) error {
	jobs := make([]jobRuntime, 0, len(cfg.Jobs))
	allPaths := make([]string, 0)

	for _, jobCfg := range cfg.Jobs {
		ws := make([]*watcher, 0, len(jobCfg.LogFiles))
		for _, p := range jobCfg.LogFiles {
			info, err := os.Stat(p)
			if err != nil {
				return fmt.Errorf("stat log file %s: %w", p, err)
			}
			ws = append(ws, &watcher{
				path:        p,
				offset:      info.Size(), // start at end to only read new lines
				lastLogTime: time.Now(),
				reader:      bufio.NewReader(nil),
			})
			allPaths = append(allPaths, p)
		}

		jobs = append(jobs, jobRuntime{
			config:   jobCfg,
			watchers: ws,
		})
	}

	defer func() {
		for _, job := range jobs {
			closeWatchers(job.watchers)
		}
	}()

	fsWatcher, fsEventCh, fsErrCh := newFSWatcher(allPaths)
	defer closeFSWatcher(fsWatcher)
	if fsWatcher == nil {
		log.Printf("fsnotify disabled, falling back to interval polling only")
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()

	processJob := func(job *jobRuntime, trigger string) {
		now := time.Now()
		allIdle := true
		var idlePaths []string

		for _, w := range job.watchers {
			lastLine, err := readNewLines(w)
			if err != nil {
				log.Printf("read error (%s): %v", w.path, err)
			}
			if lastLine != "" {
				log.Printf("[tail %s] %s", w.path, lastLine)
			}
			if now.Sub(w.lastLogTime) >= job.config.Idle {
				idlePaths = append(idlePaths, w.path)
			} else {
				allIdle = false
			}
		}

		if !allIdle {
			return
		}

		log.Printf("No log output for %s on %s (program: %s, trigger: %s)", job.config.Idle, strings.Join(idlePaths, ","), job.config.Program, trigger)

		if err := restartProgram(job.config.Program); err != nil {
			log.Printf("restart failed (program: %s): %v", job.config.Program, err)
			return
		}

		for _, other := range job.watchers {
			other.lastLogTime = time.Now()
		}
	}

	for {
		select {
		case <-ticker.C:
			for i := range jobs {
				processJob(&jobs[i], "interval")
			}
		case evt := <-fsEventCh:
			if relevantFSNotifyEvent(evt) {
				for i := range jobs {
					processJob(&jobs[i], "fsnotify")
				}
			}
		case err := <-fsErrCh:
			log.Printf("fsnotify error: %v", err)
		case sig := <-sigCh:
			log.Printf("Received %s, exiting", sig)
			return nil
		}
	}
}

func closeWatchers(watchers []*watcher) {
	for _, w := range watchers {
		if w != nil && w.file != nil {
			_ = w.file.Close()
		}
	}
}

func newFSWatcher(paths []string) (*fsnotify.Watcher, <-chan fsnotify.Event, <-chan error) {
	uniq := map[string]struct{}{}
	for _, p := range paths {
		uniq[p] = struct{}{}
	}

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		log.Printf("fsnotify init failed: %v", err)
		return nil, nil, nil
	}

	for p := range uniq {
		if err := watcher.Add(p); err != nil {
			log.Printf("fsnotify add %s failed: %v", p, err)
		}
	}

	return watcher, watcher.Events, watcher.Errors
}

func closeFSWatcher(w *fsnotify.Watcher) {
	if w == nil {
		return
	}
	_ = w.Close()
}

func relevantFSNotifyEvent(evt fsnotify.Event) bool {
	return evt.Op&(fsnotify.Write|fsnotify.Create|fsnotify.Rename|fsnotify.Chmod) != 0
}

func readNewLines(w *watcher) (string, error) {
	info, err := os.Stat(w.path)
	if err != nil {
		return "", fmt.Errorf("stat: %w", err)
	}

	// handle truncation or rotation by resetting offset and reopening
	if info.Size() < w.offset {
		w.offset = 0
		if w.file != nil {
			_ = (w.file).Close()
			w.file = nil
		}
	}

	if w.file == nil {
		f, err := os.Open(w.path)
		if err != nil {
			return "", fmt.Errorf("open: %w", err)
		}
		w.file = f
	}

	if _, err := (w.file).Seek(w.offset, io.SeekStart); err != nil {
		return "", fmt.Errorf("seek: %w", err)
	}

	w.reader.Reset(w.file)

	var (
		lastLine string
		hadLine  bool
	)

	for {
		line, err := w.reader.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(line) > 0 {
					w.offset += int64(len(line))
					lastLine = strings.TrimRight(line, "\n")
					hadLine = true
				}
				if hadLine {
					w.lastLogTime = time.Now()
				}
				return lastLine, nil
			}
			return "", fmt.Errorf("read: %w", err)
		}

		w.offset += int64(len(line))
		lastLine = strings.TrimRight(line, "\n")
		hadLine = true
		w.lastLogTime = time.Now()
	}
}

func restartProgram(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "supervisorctl", "restart", name)
	output, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("supervisorctl restart: %w (output: %s)", err, strings.TrimSpace(string(output)))
	}

	log.Printf("supervisorctl restart output: %s", strings.TrimSpace(string(output)))
	return nil
}

func daemonize(args []string) error {
	exePath, err := os.Executable()
	if err != nil {
		return fmt.Errorf("find executable: %w", err)
	}

	exeDir := filepath.Dir(exePath)
	logDir := filepath.Join(exeDir, "logs")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}

	logPath := filepath.Join(logDir, "logmonitoring.log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open log file: %w", err)
	}

	childArgs := stripDaemonFlag(os.Args[1:])
	cmd := exec.Command(exePath, childArgs...)
	cmd.Env = append(os.Environ(), "LOGMON_DAEMONIZED=1")
	cmd.Stdout = f
	cmd.Stderr = f
	cmd.Dir = exeDir

	setCmdSysProcAttr(cmd)

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}

	log.Printf("Started daemon pid=%d log=%s", cmd.Process.Pid, logPath)
	return nil
}

func stripDaemonFlag(args []string) []string {
	result := make([]string, 0, len(args))
	skipNext := false
	for i, a := range args {
		if skipNext {
			skipNext = false
			continue
		}
		switch a {
		case "-d", "--daemon", "-daemon":
			continue
		case "--":
			result = append(result, args[i:]...)
			return result
		default:
			result = append(result, a)
		}
	}
	return result
}

func normalizeArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		switch {
		case a == "-c":
			out = append(out, "-config")
		case a == "--config":
			out = append(out, "-config")
		case strings.HasPrefix(a, "--config="):
			out = append(out, "-config"+strings.TrimPrefix(a, "--config"))
		case a == "-d":
			out = append(out, "-daemon")
		case a == "--daemon":
			out = append(out, "-daemon")
		case strings.HasPrefix(a, "--daemon="):
			out = append(out, "-daemon"+strings.TrimPrefix(a, "--daemon"))
		default:
			out = append(out, a)
		}
	}
	return out
}
