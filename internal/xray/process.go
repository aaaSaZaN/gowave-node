package xray

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"errors"
	"github.com/aaaSaZaN/gowave-node/internal/config"
	"github.com/aaaSaZaN/gowave-node/internal/logger"
	"github.com/aaaSaZaN/gowave-node/internal/updater"
	"syscall"
)

var versionRe = regexp.MustCompile(`(?:Xray|rw-core)\s+v?([0-9]+\.[0-9]+\.[0-9]+[a-zA-Z0-9.-]*)`)

type ProcessStatus struct {
	Up  bool
	PID int
	Raw string
}

type ProcessManager struct {
	localCoreURL  string
	custom        bool
	pendingCustom bool
	activated     bool
	mu            sync.Mutex
	serviceDir    string
	controlFifo   string
	s6Available   bool
	directCmd     *exec.Cmd
	done          chan struct{}
	exitErr       error
	assetDir      string
	pendingCore   string
	configPath    string
	configSocket  *configSocket
	execPath      string
	ringBuffer    *logger.RingBuffer
}

func LocalCorePath() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(exe), "rw-core.local"), nil
}

func FindCorePath(s6Available bool) string {
	if path := os.Getenv("XRAY_CORE_PATH"); path != "" {
		if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
			return path
		}
		return ""
	}
	// In S6 Docker container, Xray is pre-baked in /usr/local/bin
	if s6Available {
		for _, p := range []string{"/usr/local/bin/rw-core", "/usr/local/bin/xray"} {
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
		}
	}

	// 1. Check adjacent to gowave-node binary (e.g. /opt/gowave-node/rw-core or /opt/gowave-node/xray)
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		for _, name := range []string{"rw-core", "xray"} {
			p := filepath.Join(exeDir, name)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
		}
	}

	// 2. Check current working directory
	for _, name := range []string{"./rw-core", "./xray"} {
		if fi, err := os.Stat(name); err == nil && !fi.IsDir() {
			if abs, err := filepath.Abs(name); err == nil {
				return abs
			}
			return name
		}
	}

	for _, path := range []string{"/usr/local/bin/rw-core", "/usr/local/bin/xray"} {
		if fi, err := os.Stat(path); err == nil && !fi.IsDir() {
			return path
		}
	}
	return ""
}

func NewProcessManager(serviceDir, configPath string, ringBuffer *logger.RingBuffer) *ProcessManager {
	if serviceDir == "" {
		serviceDir = "/run/service/xray"
	}
	controlFifo := filepath.Join(serviceDir, "supervise", "control")
	_, err := os.Stat(controlFifo)
	s6Available := err == nil
	if configPath == "" && s6Available {
		if run, err := os.ReadFile(filepath.Join(serviceDir, "run")); err == nil && !managedS6Run(run) {
			// A custom run script may still point at the original runtime file.
			configPath = filepath.Join(config.RuntimeDir(), "xray.json")
			log.Printf("[XRAY] Using file configuration for custom s6 run script")
		}
	}

	execPath := FindCorePath(s6Available)
	localCoreURL := os.Getenv("CUSTOM_CORE_URL")
	assetDir := assetDirectory(execPath)
	if localCoreURL != "" {
		localPath, err := LocalCorePath()
		if err != nil {
			log.Printf("[CORE] Failed to resolve local core path: %v", err)
		}
		if execPath == "" {
			assetDir = assetDirectory(localPath)
		}
		execPath = localPath
	}
	if localCoreURL == "" && !s6Available && execPath == "" {
		targetDir := "."
		if exe, err := os.Executable(); err == nil {
			targetDir = filepath.Dir(exe)
		}
		targetPath := filepath.Join(targetDir, "rw-core")
		targetAssets := targetDir
		if dir := os.Getenv("XRAY_LOCATION_ASSET"); dir != "" {
			targetAssets = dir
		}
		downloaded, err := updater.EnsureCore(targetPath, targetAssets)
		if downloaded != "" {
			execPath = downloaded
			assetDir = assetDirectory(execPath)
		}
		if err != nil && downloaded != "" {
			log.Printf("[CORE] geodata preparation failed: %v", err)
		} else if err != nil {
			log.Printf("[CORE] Warning: Xray core not found and auto-download failed: %v", err)
		}
	} else if execPath != "" {
		if err := updater.EnsureGeodata(assetDir); err != nil {
			log.Printf("[CORE] geodata preparation failed: %v", err)
		}
	}

	return &ProcessManager{
		localCoreURL: localCoreURL,
		serviceDir:   serviceDir,
		controlFifo:  controlFifo,
		s6Available:  s6Available,
		configPath:   configPath,
		assetDir:     assetDir,
		custom:       localCoreURL != "" || updater.IsCustomCore(execPath),
		execPath:     execPath,
		ringBuffer:   ringBuffer,
	}
}

// configSource is called with p.mu held.
func (p *ProcessManager) configSource() (*configSocket, error) {
	if p.configSocket == nil {
		source, err := newConfigSocket()
		if err != nil {
			return nil, err
		}
		p.configSocket = source
	}
	return p.configSocket, nil
}

func (p *ProcessManager) CloseConfigSocket() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.configSocket == nil {
		return nil
	}
	err := p.configSocket.close()
	p.configSocket = nil
	return err
}

func (p *ProcessManager) HasLocalCoreOverride() bool { return p.localCoreURL != "" }

func (p *ProcessManager) GetExecPath() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.execPath
}

func (p *ProcessManager) SetExecPath(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.execPath = path
}

func (p *ProcessManager) IsControlAvailable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.s6Available || p.execPath != ""
}

func assetDirectory(core string) string {
	if dir := os.Getenv("XRAY_LOCATION_ASSET"); dir != "" {
		return dir
	}
	for _, dir := range []string{filepath.Dir(core), "/usr/local/share/xray", "/opt/gowave-node", "/usr/share/xray"} {
		if _, err := os.Stat(filepath.Join(dir, "geoip.dat")); err == nil {
			return dir
		}
	}
	return filepath.Dir(core)
}

func GeodataDirectory() (string, error) {
	serviceDir := os.Getenv("XRAY_S6_SERVICE_DIR")
	if serviceDir == "" {
		serviceDir = "/run/service/xray"
	}
	_, err := os.Stat(filepath.Join(serviceDir, "supervise", "control"))
	core := FindCorePath(err == nil)
	if core == "" {
		core, err = LocalCorePath()
		if err != nil {
			return "", err
		}
	}
	return assetDirectory(core), nil
}

// PreparedArtifacts holds core and geodata staged during network I/O before
// taking the controller's state.Operation write lock.
type PreparedArtifacts struct {
	process       *ProcessManager
	execPath      string
	candidate     string
	pendingCustom bool
	geodata       *updater.StagedGeodata
	applied       bool
}

// Discard deletes temporary staged artifacts if Apply was not called.
func (a *PreparedArtifacts) Discard() {
	if a == nil || a.applied {
		return
	}
	if a.geodata != nil {
		a.geodata.Discard()
	}
	if a.candidate != "" && a.candidate != a.execPath && a.candidate != a.execPath+".stock" {
		_ = os.Remove(a.candidate)
	}
	a.candidate = ""
	a.applied = true
}

// Apply installs staged geodata and records the pending core.
// Called with the controller's state.Operation write lock held.
func (a *PreparedArtifacts) Apply() (func(bool) error, error) {
	if a == nil {
		return nil, nil
	}
	finish, err := a.geodata.Install()
	if err != nil {
		a.Discard()
		return nil, err
	}
	a.process.mu.Lock()
	oldPending := a.process.pendingCore
	execPath := a.process.execPath
	a.process.pendingCore = a.candidate
	a.process.pendingCustom = a.pendingCustom
	a.process.mu.Unlock()
	if oldPending != "" && oldPending != execPath && oldPending != execPath+".stock" && oldPending != a.candidate {
		_ = os.Remove(oldPending)
	}
	a.applied = true
	return finish, nil
}

// StagePrepare validates and downloads core and geodata artifacts without
// holding the controller's state.Operation gate.
func (p *ProcessManager) StagePrepare(ctx context.Context, geodata interface{}) (*PreparedArtifacts, error) {
	p.mu.Lock()
	execPath, assetDir := p.execPath, p.assetDir
	p.mu.Unlock()
	candidate := execPath
	pendingCustom := p.HasLocalCoreOverride()
	if pendingCustom {
		if cfg, ok := geodata.(map[string]interface{}); ok && cfg["core"] != nil {
			log.Printf("[XRAY] Ignoring panel core because CUSTOM_CORE_URL is set")
		}
		if err := p.ensureLocalCore(ctx, execPath); err != nil {
			return nil, err
		}
	} else {
		var err error
		candidate, err = updater.PrepareCore(ctx, execPath, geodata)
		if err != nil {
			return nil, err
		}
		if cfg, ok := geodata.(map[string]interface{}); ok {
			pendingCustom = cfg["core"] != nil
		}
	}
	stagedGeodata, err := updater.StageAssets(ctx, assetDir, geodata)
	if err != nil {
		if candidate != "" && candidate != execPath && candidate != execPath+".stock" {
			_ = os.Remove(candidate)
		}
		return nil, err
	}
	return &PreparedArtifacts{
		process:       p,
		execPath:      execPath,
		candidate:     candidate,
		pendingCustom: pendingCustom,
		geodata:       stagedGeodata,
	}, nil
}

// Prepare is called with the controller's state.Operation gate held.
func (p *ProcessManager) Prepare(ctx context.Context, geodata interface{}) (func(bool) error, error) {
	prepared, err := p.StagePrepare(ctx, geodata)
	if err != nil {
		return nil, err
	}
	defer prepared.Discard()
	return prepared.Apply()
}

func (p *ProcessManager) ensureLocalCore(ctx context.Context, path string) error {
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return err
	}
	unlock, err := updater.LockTarget(path)
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		return err
	}
	candidate, err := updater.DownloadLocalCore(ctx, p.localCoreURL, os.Getenv("CUSTOM_CORE_SHA256"))
	if err != nil {
		return err
	}
	defer os.Remove(candidate)
	return updater.AtomicReplace(candidate, path)
}

// ValidateConfig is called with the controller's state.Operation gate held.
func (p *ProcessManager) ValidateConfig(ctx context.Context, cfg map[string]interface{}) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	p.mu.Lock()
	path, assetDir, configPath := p.execPath, p.assetDir, p.configPath
	if p.pendingCore != "" {
		path = p.pendingCore
	}
	var source *configSocket
	if configPath == "" {
		source, err = p.configSource()
	}
	p.mu.Unlock()
	if err != nil {
		return err
	}

	var configArg string
	if source != nil {
		source.setCandidate(data)
		defer source.setCandidate(nil)
		configArg = source.address + ":" + candidateCoreConfig
	} else {
		dir := filepath.Dir(configPath)
		if err := os.MkdirAll(dir, 0700); err != nil {
			return err
		}
		// Xray checks the extension of regular configuration files.
		stage, err := os.CreateTemp(dir, ".xray-validate-*.json")
		if err != nil {
			return err
		}
		configArg = stage.Name()
		defer os.Remove(configArg)
		_, err = stage.Write(data)
		if err = errors.Join(err, stage.Close()); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	log.Printf("[XRAY] Validating configuration with core %s...", path)
	cmd := exec.CommandContext(ctx, path, "run", "-test", "-format", "json", "-config", configArg)
	cmd.Env = append(os.Environ(), "XRAY_LOCATION_ASSET="+assetDir, "xray.location.asset="+assetDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("invalid Xray configuration: %w: %s", err, out)
	}
	log.Printf("[XRAY] Configuration validation successful")
	return nil
}
func (p *ProcessManager) Start(cfg map[string]interface{}) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.s6Available && p.directCmd != nil {
		return errors.New("core is already running")
	}
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	configArg := p.configPath
	var source *configSocket
	if configArg == "" {
		source, err = p.configSource()
		if err != nil {
			return err
		}
		configArg = source.address + ":" + activeCoreConfig
	} else if err := config.WritePrivateFile(configArg, data); err != nil {
		return err
	}
	if p.pendingCore != "" && p.pendingCore != p.execPath {
		candidate := p.pendingCore
		if err := updater.ActivateCore(candidate, p.execPath); err != nil {
			return err
		}
		p.activated = true
		if candidate != p.execPath+".stock" {
			os.Remove(candidate)
		}
		p.pendingCore = ""
	}
	p.custom = p.pendingCustom
	if source != nil {
		source.setActive(data)
	}
	if p.s6Available {
		if err := p.prepareS6Run(configArg); err != nil {
			return err
		}
		log.Printf("[XRAY] Starting core via s6 supervisor: %s", p.serviceDir)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, s6Command("s6-svc"), "-wu", "-T", "10000", "-o", p.serviceDir).CombinedOutput()
		if err != nil {
			return fmt.Errorf("s6 start: %w: %s", err, out)
		}
		return nil
	}
	log.Printf("[XRAY] Starting core: %s run -config %s", p.execPath, configArg)
	cmd := exec.Command(p.execPath, "run", "-format", "json", "-config", configArg)
	cmd.Env = append(os.Environ(), "XRAY_LOCATION_ASSET="+p.assetDir, "xray.location.asset="+p.assetDir)
	if p.ringBuffer != nil {
		// Xray writes its access and error logs to stdout; forwarding them
		// to the service log grows journald/syslog without bound on busy
		// nodes. Keep them in the bounded buffer that `xlogs` reads and
		// only pass stderr (panics, runtime failures) through.
		cmd.Stdout = p.ringBuffer
		cmd.Stderr = io.MultiWriter(os.Stderr, p.ringBuffer)
	} else {
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	}
	if err = cmd.Start(); err != nil {
		log.Printf("[XRAY] Failed to start core: %v", err)
		return err
	}
	pid := cmd.Process.Pid
	log.Printf("[XRAY] Core process started (PID: %d)", pid)
	done := make(chan struct{})
	p.done = done
	p.directCmd = cmd
	p.exitErr = nil
	go func() {
		err := cmd.Wait()
		close(done)
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.directCmd == cmd {
			p.directCmd = nil
			p.exitErr = err
		}
		if err != nil {
			log.Printf("[XRAY] Core process (PID: %d) exited: %v", pid, err)
		} else {
			log.Printf("[XRAY] Core process (PID: %d) exited cleanly", pid)
		}
	}()
	return nil
}
func (p *ProcessManager) Stop() (err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	defer func() {
		if err == nil && p.configSocket != nil {
			p.configSocket.setActive(nil)
		}
	}()
	if p.s6Available {
		log.Printf("[XRAY] Stopping core via s6 supervisor: %s", p.serviceDir)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, s6Command("s6-svc"), "-wd", "-T", "10000", "-d", p.serviceDir).CombinedOutput()
		if err != nil {
			return fmt.Errorf("s6 stop: %w: %s", err, out)
		}
		return p.restoreS6Run()
	}
	if p.directCmd == nil {
		return nil
	}
	cmd := p.directCmd
	pid := cmd.Process.Pid
	log.Printf("[XRAY] Stopping core process (PID: %d)...", pid)
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	select {
	case <-p.done:
	case <-time.After(5 * time.Second):
		if err := cmd.Process.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
			return err
		}
		<-p.done
	}
	p.directCmd = nil
	log.Printf("[XRAY] Core process (PID: %d) stopped", pid)
	return nil
}

func (p *ProcessManager) GetCoreVersion() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, p.GetExecPath(), "version")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", err
	}

	matches := versionRe.FindSubmatch(out)
	if len(matches) > 1 {
		return string(matches[1]), nil
	}

	lines := strings.Split(string(out), "\n")
	if len(lines) > 0 {
		return strings.TrimSpace(lines[0]), nil
	}
	return "unknown", nil
}

func (p *ProcessManager) GetStatus() ProcessStatus {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.s6Available {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		cmd := exec.CommandContext(ctx, s6Command("s6-svstat"), "-o", "up,pid", p.serviceDir)
		out, err := cmd.CombinedOutput()
		if err != nil {
			return ProcessStatus{Up: false, PID: 0, Raw: err.Error()}
		}
		fields := strings.Fields(string(out))
		up := len(fields) > 0 && fields[0] == "true"
		pid := 0
		if len(fields) > 1 {
			pid, _ = strconv.Atoi(fields[1])
		}
		return ProcessStatus{Up: up, PID: pid, Raw: strings.TrimSpace(string(out))}
	}

	if p.directCmd != nil && p.directCmd.Process != nil {
		select {
		case <-p.done:
			return ProcessStatus{Raw: "exited"}
		default:
		}
		pid := p.directCmd.Process.Pid
		return ProcessStatus{Up: true, PID: pid, Raw: fmt.Sprintf("up, pid %d", pid)}
	}

	return ProcessStatus{Up: false, PID: 0, Raw: "stopped"}
}

func (p *ProcessManager) GetStatusLine() string {
	st := p.GetStatus()
	if st.Up {
		return fmt.Sprintf("up (pid %d)", st.PID)
	}
	return "down"
}

func (p *ProcessManager) TailLog(lines int) []string {
	if p.ringBuffer != nil && p.ringBuffer.Size() > 0 {
		return p.ringBuffer.GetLines(lines)
	}

	logPaths := []string{"/var/log/xray/current", "/var/log/xray.log"}
	for _, lp := range logPaths {
		if _, err := os.Stat(lp); err == nil {
			cmd := exec.Command("tail", "-n", strconv.Itoa(lines), lp)
			out, err := cmd.Output()
			if err == nil {
				var res []string
				for _, line := range strings.Split(string(out), "\n") {
					line = strings.TrimSpace(line)
					if line != "" {
						res = append(res, line)
					}
				}
				return res
			}
		}
	}
	return nil
}

func (p *ProcessManager) RollbackActivation() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.activated {
		return nil
	}
	if err := updater.Rollback(p.execPath); err != nil {
		return err
	}
	p.activated = false
	p.custom = updater.IsCustomCore(p.execPath)
	return nil
}
func (p *ProcessManager) CommitActivation() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.activated {
		return
	}
	p.activated = false
	_ = os.Remove(p.execPath + ".previous")
}

func (p *ProcessManager) IsCustom() bool { p.mu.Lock(); defer p.mu.Unlock(); return p.custom }

func s6Command(name string) string {
	if dir := os.Getenv("S6_COMMAND_DIR"); dir != "" {
		return filepath.Join(dir, name)
	}
	fixed := filepath.Join("/command", name)
	if _, err := os.Stat(fixed); err == nil {
		return fixed
	}
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	return fixed
}
