package portal

import (
	"bridge-ground/internal/config"
	"bridge-ground/internal/logging"
	"bridge-ground/internal/server"
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// defaultSettingsDir holds the built-in settings directory for each known app.
// %USERPROFILE% is expanded at runtime so the path works on any machine.
// config.json settingsDir overrides these defaults when set.
var defaultSettingsDir = map[string]string{
	"Bridge-Ground":   `%APPDATA%\TTI\BridgeGround`,
	"Gido":            `%USERPROFILE%\AppData\Local\com.tti.gido`,
	"Gido-Touch":      `%USERPROFILE%\AppData\Local\com.tti.gido-touch`,
	"Gido-Touch-Mini": `%USERPROFILE%\AppData\Local\com.tti.gido-touch-mini`,
	"Grain-Link":      `%USERPROFILE%\AppData\Local\com.tti.grain-link`,
	// WONDER MAP TOUCH (wonder-screen-factor) keeps its settings under C:\SignageData.
	"WONDER-MAP-TOUCH": `C:\SignageData\wonder-map\settings`,
}

// defaultSettingsFiles holds the built-in file list for each known app.
// An empty slice means "scan for all *settings.json files in the directory".
// config.json settingsFiles overrides these defaults when set.
var defaultSettingsFiles = map[string][]string{
	"Bridge-Ground": {"config.json"},
}

// Manager handles Portal CMS device registration and periodic status reporting.
type Manager struct {
	mu          sync.Mutex
	cfg         *config.Config
	apps        *server.AppRegistry
	saveConfig  func(*config.Config) error
	client      *Client
	startTime   time.Time
	rtdb        *rtdbClient
	rtdbWatched map[string]struct{} // deviceIDs already subscribed to signals
}

// NewManager creates a portal Manager.
func NewManager(cfg *config.Config, apps *server.AppRegistry, saveConfig func(*config.Config) error) *Manager {
	return &Manager{
		cfg:         cfg,
		apps:        apps,
		saveConfig:  saveConfig,
		startTime:   time.Now(),
		rtdbWatched: make(map[string]struct{}),
	}
}

// Start begins the registration, approval-polling, and heartbeat loop.
// Returns immediately if workerBaseUrl or registrationToken are not configured.
func (m *Manager) Start() {
	ps := &m.cfg.PortalSettings
	if ps.WorkerBaseURL == "" || ps.RegistrationToken == "" {
		logging.Info("PORTAL", "Not configured (workerBaseUrl or registrationToken missing)")
		return
	}
	m.client = NewClient(ps.WorkerBaseURL)

	if ps.FirebaseDatabaseURL != "" {
		m.rtdb = newRTDBClient(ps.FirebaseDatabaseURL)
	}

	// Remove duplicate app entries that may have accumulated from hostname changes.
	m.mu.Lock()
	if m.deduplicateDevices() {
		if err := m.saveConfig(m.cfg); err != nil {
			logging.Warn("PORTAL", fmt.Sprintf("Failed to save config after deduplication: %v", err))
		} else {
			logging.Info("PORTAL", "Removed duplicate device entries from config")
		}
	}
	m.mu.Unlock()

	m.registerSelf()

	interval := ps.StatusReportIntervalSecs
	if interval <= 0 {
		interval = 900
	}
	ticker := time.NewTicker(time.Duration(interval) * time.Second)
	defer ticker.Stop()

	// Approval-polling runs independently so newly registered devices pick up
	// credentials as soon as the admin approves them.
	go m.approvalPollLoop()

	// Subscribe to RTDB signals for already-approved devices.
	m.subscribeApprovedDevices()

	// Run immediately on start so already-approved devices report online right away.
	m.registerNewApps()
	m.sendHeartbeat()

	for range ticker.C {
		m.registerNewApps()
		m.sendHeartbeat()
	}
}

// deduplicateDevices removes duplicate entries for the same app name, keeping
// the entry with the most complete credentials (deviceId > pendingId > neither).
// Must be called with m.mu held. Returns true if any entries were removed.
func (m *Manager) deduplicateDevices() bool {
	best := make(map[string]config.PortalDevice)
	order := make([]string, 0, len(m.cfg.PortalSettings.Devices))

	for _, d := range m.cfg.PortalSettings.Devices {
		existing, found := best[d.AppName]
		if !found {
			best[d.AppName] = d
			order = append(order, d.AppName)
		} else if d.DeviceID != "" && existing.DeviceID == "" {
			// Prefer the fully-approved entry.
			best[d.AppName] = d
		}
	}

	if len(best) == len(m.cfg.PortalSettings.Devices) {
		return false // no duplicates
	}

	deduped := make([]config.PortalDevice, 0, len(best))
	for _, name := range order {
		deduped = append(deduped, best[name])
	}
	m.cfg.PortalSettings.Devices = deduped
	return true
}

// registerSelf registers Bridge-Ground itself if not already registered.
// If BG is already registered but its hostname changed, the config is updated in place.
func (m *Manager) registerSelf() {
	hostname, _ := os.Hostname()

	m.mu.Lock()
	existing := m.findDevice("Bridge-Ground")
	if existing != nil {
		hostnameChanged := existing.Hostname != hostname
		if hostnameChanged {
			existing.Hostname = hostname
		}
		m.mu.Unlock()
		if hostnameChanged {
			if err := m.saveConfig(m.cfg); err != nil {
				logging.Warn("PORTAL", fmt.Sprintf("Failed to save config after hostname update for Bridge-Ground: %v", err))
			}
			logging.Info("PORTAL", fmt.Sprintf("Updated Bridge-Ground hostname to %s", hostname))
		}
		return
	}
	m.mu.Unlock()

	resp, err := m.client.Register(m.cfg.PortalSettings.RegistrationToken, RegisterRequest{
		AppName:  "Bridge-Ground",
		Hostname: hostname,
		IP:       localIP(),
	})
	if err != nil {
		logging.Error("PORTAL", fmt.Sprintf("Self-registration failed: %v", err))
		return
	}

	m.mu.Lock()
	m.upsertDevice(config.PortalDevice{
		AppName:   "Bridge-Ground",
		Hostname:  hostname,
		PendingID: resp.PendingID,
	})
	m.mu.Unlock()

	if err := m.saveConfig(m.cfg); err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Failed to save config after self-registration: %v", err))
	}
	logging.Info("PORTAL", fmt.Sprintf("Registered self as Bridge-Ground (%s), pendingId=%s", hostname, resp.PendingID))
}

// registerNewApps registers any apps that the AppRegistry reports but that are
// not yet in the portal config. If an app is already registered but its hostname
// changed, the config entry is updated in place (no re-registration).
func (m *Manager) registerNewApps() {
	for _, app := range m.apps.List() {
		m.mu.Lock()
		existing := m.findDevice(app.Name)
		if existing != nil {
			// Approved devices (deviceId set) represent a specific registered machine.
			// Ignore all other instances of the same app type to prevent spurious
			// hostname overwrites when multiple machines run the same app.
			// Pending devices update their hostname to track the current instance.
			if existing.DeviceID != "" || existing.Hostname == app.Hostname {
				m.mu.Unlock()
				continue
			}
			existing.Hostname = app.Hostname
			m.mu.Unlock()
			if err := m.saveConfig(m.cfg); err != nil {
				logging.Warn("PORTAL", fmt.Sprintf("Failed to save config after hostname update for %s: %v", app.Name, err))
			}
			logging.Info("PORTAL", fmt.Sprintf("Updated hostname for %s to %s", app.Name, app.Hostname))
			continue
		}
		m.mu.Unlock()

		ip := app.IP
		if ip == "" {
			ip = localIP()
		}

		resp, err := m.client.Register(m.cfg.PortalSettings.RegistrationToken, RegisterRequest{
			AppName:  app.Name,
			Hostname: app.Hostname,
			IP:       ip,
		})
		if err != nil {
			logging.Error("PORTAL", fmt.Sprintf("Registration failed for %s (%s): %v", app.Name, app.Hostname, err))
			continue
		}

		m.mu.Lock()
		m.upsertDevice(config.PortalDevice{
			AppName:   app.Name,
			Hostname:  app.Hostname,
			PendingID: resp.PendingID,
		})
		m.mu.Unlock()

		if err := m.saveConfig(m.cfg); err != nil {
			logging.Warn("PORTAL", fmt.Sprintf("Failed to save config after app registration: %v", err))
		}
		logging.Info("PORTAL", fmt.Sprintf("Registered app %s (%s), pendingId=%s", app.Name, app.Hostname, resp.PendingID))
	}
}

// approvalPollLoop polls GET /v1/device for every device that has a PendingID but no
// DeviceID yet.
func (m *Manager) approvalPollLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for range ticker.C {
		m.mu.Lock()
		devices := make([]config.PortalDevice, len(m.cfg.PortalSettings.Devices))
		copy(devices, m.cfg.PortalSettings.Devices)
		m.mu.Unlock()

		changed := false
		for _, d := range devices {
			if d.PendingID == "" || d.DeviceID != "" {
				continue
			}
			resp, err := m.client.PollForApproval(m.cfg.PortalSettings.RegistrationToken, d.PendingID)
			if err != nil {
				logging.Warn("PORTAL", fmt.Sprintf("Approval poll failed for %s (%s): %v", d.AppName, d.Hostname, err))
				continue
			}

			switch resp.Status {
			case "approved":
				m.mu.Lock()
				entry := m.findDevice(d.AppName)
				if entry != nil {
					entry.DeviceID    = resp.DeviceID
					entry.DeviceToken = resp.DeviceToken
				}
				m.mu.Unlock()

				changed = true
				logging.Info("PORTAL", fmt.Sprintf("Approval received for %s (%s): deviceId=%s", d.AppName, d.Hostname, resp.DeviceID))

			case "pending":
				// still waiting, do nothing

			default:
				// Stale, rejected, or no longer found in Portal — clear pendingID so
				// registerNewApps() will submit a fresh registration request.
				m.mu.Lock()
				entry := m.findDevice(d.AppName)
				if entry != nil && entry.PendingID == d.PendingID && entry.DeviceID == "" {
					entry.PendingID = ""
					changed = true
				}
				m.mu.Unlock()
				logging.Info("PORTAL", fmt.Sprintf("Cleared stale pendingID for %s (status=%q)", d.AppName, resp.Status))
			}
		}

		if changed {
			if err := m.saveConfig(m.cfg); err != nil {
				logging.Warn("PORTAL", fmt.Sprintf("Failed to save config after approval: %v", err))
			}
			go m.sendHeartbeat()
			m.subscribeApprovedDevices()
		}
	}
}

// subscribeApprovedDevices opens one RTDB SSE connection per approved device on
// the unified "signals/{deviceID}" path. A single connection carries both screenshot
// and log signals, keeping the total connection count at N_devices + 1 (Portal).
// Safe to call multiple times (idempotent).
func (m *Manager) subscribeApprovedDevices() {
	if m.rtdb == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.cfg.PortalSettings.Devices {
		if d.DeviceID == "" {
			continue
		}
		if _, already := m.rtdbWatched[d.DeviceID]; already {
			continue
		}
		m.rtdb.Subscribe("signals", d.DeviceID, m.handleSignal)
		m.rtdbWatched[d.DeviceID] = struct{}{}
		logging.Info("RTDB", fmt.Sprintf("Subscribed to signals for %s (%s)", d.AppName, d.DeviceID))
	}
}

// handleSignal routes an incoming RTDB signal to the appropriate handler.
// extra is encoded as "type:date:seq" by handleSignalPut (e.g. "log:2026-06-05:3" or "screenshot::0").
func (m *Manager) handleSignal(deviceID, extra string) {
	parts := strings.SplitN(extra, ":", 3)
	signalType := parts[0]
	date := ""
	var seq int64
	if len(parts) > 1 {
		date = parts[1]
	}
	if len(parts) > 2 {
		seq, _ = strconv.ParseInt(parts[2], 10, 64)
	}

	switch signalType {
	case "screenshot":
		m.rtdb.Delete("signals", deviceID)
		m.mu.Lock()
		bg := m.selfDevice()
		if bg == nil || bg.DeviceToken == "" || bg.DeviceID == deviceID {
			// Ignore: BG itself is never a screenshot target.
			m.mu.Unlock()
			return
		}
		bgToken := bg.DeviceToken
		devices := make([]config.PortalDevice, len(m.cfg.PortalSettings.Devices))
		copy(devices, m.cfg.PortalSettings.Devices)
		m.mu.Unlock()
		go m.uploadScreenshotForDevice(bgToken, deviceID, devices)

	case "log":
		m.rtdb.Delete("signals", deviceID)
		m.mu.Lock()
		devices := make([]config.PortalDevice, len(m.cfg.PortalSettings.Devices))
		copy(devices, m.cfg.PortalSettings.Devices)
		m.mu.Unlock()
		go m.uploadLogsForDevice(deviceID, date, seq, devices)

	case "settings":
		m.rtdb.Delete("signals", deviceID)
		m.mu.Lock()
		bg := m.selfDevice()
		if bg == nil || bg.DeviceToken == "" {
			m.mu.Unlock()
			return
		}
		bgToken := bg.DeviceToken
		devices := make([]config.PortalDevice, len(m.cfg.PortalSettings.Devices))
		copy(devices, m.cfg.PortalSettings.Devices)
		m.mu.Unlock()
		go m.uploadSettingsForDevice(bgToken, deviceID, devices)

	case "script":
		m.rtdb.Delete("signals", deviceID)
		m.mu.Lock()
		bg := m.selfDevice()
		if bg == nil || bg.DeviceToken == "" {
			m.mu.Unlock()
			return
		}
		bgToken := bg.DeviceToken
		m.mu.Unlock()
		go m.runScriptForDevice(bgToken, deviceID)
	}
}

// uploadLogsForDevice reads log entries for the given date (YYYY-MM-DD; empty = today)
// and writes them to RTDB logs/{deviceID}. seq is echoed back so Portal can correlate
// the response to the exact request without relying on clock synchronization.
func (m *Manager) uploadLogsForDevice(deviceID, date string, seq int64, devices []config.PortalDevice) {
	var target *config.PortalDevice
	for i := range devices {
		if devices[i].DeviceID == deviceID {
			target = &devices[i]
			break
		}
	}
	if target == nil {
		return
	}

	now      := time.Now()
	fromDate := date
	toDate   := date
	if fromDate == "" {
		fromDate = now.Format("2006-01-02")
		toDate   = fromDate
	}

	var entries []logging.LogEntry
	if target.AppName == "Bridge-Ground" {
		entries = logging.GetEntriesForRange(fromDate, toDate)
	} else {
		app, ok := m.findAppInfo(target.AppName, target.Hostname)
		if !ok || app.LogDir == "" || app.LogPrefix == "" {
			// Write empty result so the portal knows the request was handled.
			_ = m.rtdb.Put("logs", deviceID, map[string]interface{}{"entries": []interface{}{}, "at": now.UnixMilli(), "seq": seq})
			return
		}
		entries = logging.ReadAppLogsFromDir(app.LogDir, app.LogPrefix, fromDate, toDate)
	}

	logEntries := make([]LogEntry, len(entries))
	for i, e := range entries {
		logEntries[i] = LogEntry{Timestamp: e.Timestamp, Level: e.Level, Tag: e.Tag, Message: e.Message}
	}

	payload := map[string]interface{}{
		"entries": logEntries,
		"at":      now.UnixMilli(),
		"seq":     seq,
	}

	if err := m.rtdb.Put("logs", deviceID, payload); err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Log upload failed for %s: %v", target.AppName, err))
	} else {
		logging.Info("PORTAL", fmt.Sprintf("Logs uploaded for %s (%s): %d entries", target.AppName, target.Hostname, len(entries)))
	}
}

// uploadSettingsForDevice reads settings files and uploads them to Portal.
// settingsDir and settingsFiles in config.json override the built-in defaults.
// A settingsDir of "." is treated as empty (use the built-in default) to
// preserve compatibility with configs created by the old package-based installer.
func (m *Manager) uploadSettingsForDevice(bgToken, deviceID string, devices []config.PortalDevice) {
	var target *config.PortalDevice
	for i := range devices {
		if devices[i].DeviceID == deviceID {
			target = &devices[i]
			break
		}
	}
	if target == nil {
		return
	}

	// Use config.json value if set (and not the legacy "."), otherwise fall back to built-in default.
	settingsDirRaw := target.SettingsDir
	if settingsDirRaw == "" || settingsDirRaw == "." {
		settingsDirRaw = defaultSettingsDir[target.AppName]
	}
	if settingsDirRaw == "" {
		logging.Warn("PORTAL", fmt.Sprintf("No settingsDir for %s (%s) — skipping", target.AppName, deviceID))
		return
	}

	settingsFiles := target.SettingsFiles
	if len(settingsFiles) == 0 {
		settingsFiles = defaultSettingsFiles[target.AppName]
	}

	dir := resolveSettingsDir(settingsDirRaw)
	logging.Info("PORTAL", fmt.Sprintf("Settings dir for %s: %s", target.AppName, dir))

	files := readSettingsFiles(dir, settingsFiles)
	if len(files) == 0 {
		logging.Info("PORTAL", fmt.Sprintf("No settings files found in %s for %s", dir, target.AppName))
		return
	}

	if err := m.client.UploadSettings(bgToken, SettingsRequest{
		DeviceID: deviceID,
		Files:    files,
	}); err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Settings upload failed for %s: %v", target.AppName, err))
	} else {
		logging.Info("PORTAL", fmt.Sprintf("Settings uploaded for %s (%s): %d file(s)", target.AppName, target.Hostname, len(files)))
	}
}

// scriptExecTimeout bounds how long a single Portal-issued script may run before
// it is killed, so a hanging script can't block this goroutine forever.
const scriptExecTimeout = 5 * time.Minute

// scriptOutputDirRaw is the fixed directory a script's output artifacts are
// expected to be written to (a single well-known location, not a per-run
// temp dir, so ad hoc scripts can hardcode it). %APPDATA% is expanded at
// runtime via resolveSettingsDir/expandEnvVars.
const scriptOutputDirRaw = `%APPDATA%\TTI\BridgeGround\script-output`

// scriptOutputDirEnvVar is the environment variable name exposing the resolved
// scriptOutputDirRaw path to a running script, so it doesn't need to hardcode it.
const scriptOutputDirEnvVar = "BG_SCRIPT_OUTPUT_DIR"

const (
	maxScriptArtifactFiles = 20               // cap on how many output files are picked up per run
	maxScriptArtifactBytes = 25 * 1024 * 1024 // matches the Worker's per-file upload limit
)

// runScriptForDevice fetches a pending script for deviceID from Portal and runs it.
// The script always executes on this machine regardless of which logical device
// deviceID refers to — Bridge-Ground and the floor-guide app it manages share one
// host — so unlike uploadScreenshotForDevice/uploadSettingsForDevice there is no
// per-app target lookup. Called from a goroutine.
func (m *Manager) runScriptForDevice(bgToken, deviceID string) {
	pending, err := m.client.GetPendingScript(bgToken, deviceID)
	if err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Script fetch failed for %s: %v", deviceID, err))
		return
	}
	if pending == nil || !pending.Pending {
		return
	}

	outDir := resolveSettingsDir(scriptOutputDirRaw)
	if err := os.RemoveAll(outDir); err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Failed to clear script output dir %s: %v", outDir, err))
	}
	if err := os.MkdirAll(outDir, 0755); err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Failed to create script output dir %s: %v", outDir, err))
	}

	ctx, cancel := context.WithTimeout(context.Background(), scriptExecTimeout)
	defer cancel()

	start := time.Now()
	stdout, stderr, exitCode, runErr := runPowerShellScript(ctx, pending.Script, outDir)
	durationMs := time.Since(start).Milliseconds()
	if runErr != nil {
		if stderr != "" {
			stderr += "\n"
		}
		stderr += runErr.Error()
	}

	artifacts := m.collectScriptArtifacts(bgToken, deviceID, pending.Seq, outDir)
	_ = os.RemoveAll(outDir) // best-effort cleanup; next run recreates it

	if err := m.client.SendScriptResult(bgToken, deviceID, ScriptResultRequest{
		Seq:        pending.Seq,
		ExitCode:   exitCode,
		Stdout:     stdout,
		Stderr:     stderr,
		DurationMs: durationMs,
		Artifacts:  artifacts,
	}); err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Script result upload failed for %s: %v", deviceID, err))
	} else {
		logging.Info("PORTAL", fmt.Sprintf("Script executed for %s (exit=%d, %dms, %d artifact(s))", deviceID, exitCode, durationMs, len(artifacts)))
	}
}

// collectScriptArtifacts uploads each top-level file found in dir and returns
// metadata for the ones that succeeded. Oversized or excess files are skipped
// with a warning log rather than failing the whole result.
func (m *Manager) collectScriptArtifacts(bgToken, deviceID string, seq int64, dir string) []ScriptArtifact {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var artifacts []ScriptArtifact
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if len(artifacts) >= maxScriptArtifactFiles {
			logging.Warn("PORTAL", fmt.Sprintf("Script output dir has more than %d files for %s — remaining files skipped", maxScriptArtifactFiles, deviceID))
			break
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.Size() > maxScriptArtifactBytes {
			logging.Warn("PORTAL", fmt.Sprintf("Script artifact %s (%d bytes) exceeds %d bytes — skipped", entry.Name(), info.Size(), maxScriptArtifactBytes))
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			logging.Warn("PORTAL", fmt.Sprintf("Failed to read script artifact %s: %v", entry.Name(), err))
			continue
		}
		if err := m.client.UploadScriptArtifact(bgToken, deviceID, seq, entry.Name(), data); err != nil {
			logging.Warn("PORTAL", fmt.Sprintf("Failed to upload script artifact %s: %v", entry.Name(), err))
			continue
		}
		artifacts = append(artifacts, ScriptArtifact{Name: entry.Name(), Size: info.Size()})
	}
	return artifacts
}

// resolveSettingsDir expands environment variables and resolves relative paths
// against the BG executable directory.
// Supports both %VAR% (Windows) and $VAR style variables.
func resolveSettingsDir(dir string) string {
	dir = expandEnvVars(dir)
	if !filepath.IsAbs(dir) {
		if exePath, err := os.Executable(); err == nil {
			return filepath.Join(filepath.Dir(exePath), dir)
		}
		return dir
	}
	return filepath.Clean(dir)
}

// expandEnvVars expands both %VAR% (Windows) and $VAR style environment variables.
func expandEnvVars(s string) string {
	// Expand %VAR% style
	for {
		start := strings.Index(s, "%")
		if start < 0 {
			break
		}
		end := strings.Index(s[start+1:], "%")
		if end < 0 {
			break
		}
		end += start + 1
		key := s[start+1 : end]
		s = s[:start] + os.Getenv(key) + s[end+1:]
	}
	// Expand $VAR style
	return os.ExpandEnv(s)
}

// readSettingsFiles reads settings files from dir and returns their raw content as strings
// to preserve original JSON field order.
// If specificFiles is non-empty, only those filenames are read.
// Otherwise all files whose names end in "settings.json" are included.
// Returns an empty map when the directory cannot be opened.
func readSettingsFiles(dir string, specificFiles []string) map[string]string {
	files := make(map[string]string)

	if len(specificFiles) > 0 {
		for _, name := range specificFiles {
			data, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				logging.Warn("PORTAL", fmt.Sprintf("Cannot read %s in %s: %v", name, dir, err))
				continue
			}
			files[name] = string(data)
		}
		return files
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Cannot open settingsDir %s: %v", dir, err))
		return files
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasSuffix(name, "settings.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			logging.Warn("PORTAL", fmt.Sprintf("Cannot read %s in %s: %v", name, dir, err))
			continue
		}
		files[name] = string(data)
	}
	return files
}

// sendHeartbeat sends one batched heartbeat for all approved devices and handles
// screenshot/settings commands returned by the Worker.
func (m *Manager) sendHeartbeat() {
	m.mu.Lock()
	bg := m.selfDevice()
	if bg == nil || bg.DeviceID == "" || bg.DeviceToken == "" {
		m.mu.Unlock()
		return // not yet approved
	}
	bgToken  := bg.DeviceToken
	devices  := make([]config.PortalDevice, len(m.cfg.PortalSettings.Devices))
	copy(devices, m.cfg.PortalSettings.Devices)
	m.mu.Unlock()

	metrics    := CollectMetrics()
	uptimeSecs := int(time.Since(m.startTime).Seconds())
	currentIP  := localIP()

	var entries []DeviceStatusEntry
	for _, d := range devices {
		if d.DeviceID == "" {
			continue
		}
		entry := m.buildStatusEntry(d, metrics, uptimeSecs, currentIP)
		entries = append(entries, entry)
	}

	if len(entries) == 0 {
		return
	}

	heartbeatResp, err := m.client.Heartbeat(bgToken, HeartbeatRequest{Devices: entries})
	if err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Heartbeat failed: %v", err))
		return
	}
	logging.Info("PORTAL", fmt.Sprintf("Heartbeat sent: %d device(s)", len(entries)))

	// Handle per-device commands from the Worker.
	for deviceID, cmd := range heartbeatResp.Commands {
		if cmd.Screenshot {
			go m.uploadScreenshotForDevice(bgToken, deviceID, devices)
		}
		if cmd.Settings {
			go m.uploadSettingsForDevice(bgToken, deviceID, devices)
		}
	}
}

func (m *Manager) buildStatusEntry(d config.PortalDevice, metrics Metrics, uptimeSecs int, currentIP string) DeviceStatusEntry {
	if d.AppName == "Bridge-Ground" {
		return DeviceStatusEntry{
			DeviceID:    d.DeviceID,
			Status:      "online",
			IP:          currentIP,
			CPU:         metrics.CPU,
			Memory:      metrics.Memory,
			Temperature: metrics.Temperature,
			Storage:     metrics.Storage,
			Uptime:      uptimeSecs,
			Version:     config.Version,
		}
	}

	status := "offline"
	var appUptimeSecs int
	var appIP string
	var appVersion string
	if app, ok := m.findAppInfo(d.AppName, d.Hostname); ok {
		if app.Online {
			status = "online"
		}
		if app.StartedAt != nil {
			appUptimeSecs = int(time.Since(*app.StartedAt).Seconds())
		}
		appIP = app.IP
		appVersion = app.Version
	}
	if appIP == "" {
		appIP = currentIP
	}
	return DeviceStatusEntry{
		DeviceID:    d.DeviceID,
		Status:      status,
		IP:          appIP,
		CPU:         metrics.CPU,
		Memory:      metrics.Memory,
		Temperature: metrics.Temperature,
		Storage:     metrics.Storage,
		Uptime:      appUptimeSecs,
		Version:     appVersion,
	}
}

// uploadScreenshotForDevice finds the app for the given deviceID, captures a screenshot,
// and uploads it to the portal. Called from a goroutine.
func (m *Manager) uploadScreenshotForDevice(bgToken, deviceID string, devices []config.PortalDevice) {
	var target *config.PortalDevice
	for i := range devices {
		if devices[i].DeviceID == deviceID {
			target = &devices[i]
			break
		}
	}
	if target == nil || target.AppName == "Bridge-Ground" {
		return
	}

	app, ok := m.findAppInfo(target.AppName, target.Hostname)
	if !ok {
		return
	}

	var data []byte
	captured, captureErr := server.CaptureAppScreen(app.Name)
	if captureErr != nil || len(captured) == 0 {
		cached, _, _, hasCache := m.apps.GetScreenshot(app.ID)
		if !hasCache || len(cached) == 0 {
			logging.Warn("PORTAL", fmt.Sprintf("No screenshot available for %s: %v", target.AppName, captureErr))
			return
		}
		data = cached
	} else {
		m.apps.StoreScreenshot(app.ID, captured, "image/jpeg")
		data = captured
	}

	if err := m.client.UploadScreenshot(bgToken, deviceID, data); err != nil {
		logging.Warn("PORTAL", fmt.Sprintf("Screenshot upload failed for %s: %v", target.AppName, err))
	} else {
		logging.Info("PORTAL", fmt.Sprintf("Screenshot uploaded for %s (%s)", target.AppName, target.Hostname))
	}
}

// selfDevice returns BG's own PortalDevice entry. Must be called with m.mu held.
func (m *Manager) selfDevice() *config.PortalDevice {
	return m.findDevice("Bridge-Ground")
}

// findDevice returns a pointer to the first device entry matching appName, or nil.
// One entry per app name is the invariant maintained by upsertDevice and deduplicateDevices.
// Must be called with m.mu held.
func (m *Manager) findDevice(appName string) *config.PortalDevice {
	for i := range m.cfg.PortalSettings.Devices {
		d := &m.cfg.PortalSettings.Devices[i]
		if d.AppName == appName {
			return d
		}
	}
	return nil
}

// upsertDevice adds a new device entry or updates the existing one for the same app name.
// Must be called with m.mu held.
func (m *Manager) upsertDevice(d config.PortalDevice) {
	for i := range m.cfg.PortalSettings.Devices {
		e := &m.cfg.PortalSettings.Devices[i]
		if e.AppName == d.AppName {
			if d.Hostname != "" {
				e.Hostname = d.Hostname
			}
			if d.PendingID != "" {
				e.PendingID = d.PendingID
			}
			if d.DeviceID != "" {
				e.DeviceID = d.DeviceID
			}
			if d.DeviceToken != "" {
				e.DeviceToken = d.DeviceToken
			}
			return
		}
	}
	m.cfg.PortalSettings.Devices = append(m.cfg.PortalSettings.Devices, d)
}

// findAppInfo returns the AppInfo for appName, preferring an online exact
// (name+hostname) match. If the exact match is offline but an online entry
// with the same name exists (hostname changed), the online entry is returned
// so that a stale hostname in config.json does not permanently break capture.
// Falls back to any entry with a matching name when nothing better exists.
func (m *Manager) findAppInfo(appName, hostname string) (server.AppInfo, bool) {
	var exact, onlineFallback, anyFallback server.AppInfo
	hasExact, hasOnlineFallback, hasAnyFallback := false, false, false

	for _, app := range m.apps.List() {
		if app.Name != appName {
			continue
		}
		if app.Hostname == hostname {
			// Keep the most-recently-seen exact match.
			if !hasExact || app.LastSeen.After(exact.LastSeen) {
				exact = app
				hasExact = true
			}
		} else {
			// Different hostname — track the freshest online and overall entries.
			if app.Online && (!hasOnlineFallback || app.LastSeen.After(onlineFallback.LastSeen)) {
				onlineFallback = app
				hasOnlineFallback = true
			}
			if !hasAnyFallback || app.LastSeen.After(anyFallback.LastSeen) {
				anyFallback = app
				hasAnyFallback = true
			}
		}
	}

	// Online exact match — ideal.
	if hasExact && exact.Online {
		return exact, true
	}
	// Exact match is stale but there is a fresher online entry → hostname drifted.
	if hasOnlineFallback {
		if hasExact {
			logging.Warn("PORTAL", fmt.Sprintf(
				"findAppInfo: stale entry for %s (config hostname=%q offline), using online entry hostname=%q",
				appName, hostname, onlineFallback.Hostname))
		} else {
			logging.Warn("PORTAL", fmt.Sprintf(
				"findAppInfo: hostname mismatch for %s (config=%q, live=%q), using live entry",
				appName, hostname, onlineFallback.Hostname))
		}
		return onlineFallback, true
	}
	// No online entry at all — use stale exact if available, else any stale match.
	if hasExact {
		return exact, true
	}
	if hasAnyFallback {
		logging.Warn("PORTAL", fmt.Sprintf(
			"findAppInfo: hostname mismatch for %s (config=%q, live=%q), using stale entry",
			appName, hostname, anyFallback.Hostname))
	}
	return anyFallback, hasAnyFallback
}

// localIP returns this machine's preferred outbound IP address.
func localIP() string {
	conn, err := net.Dial("udp", "8.8.8.8:80")
	if err != nil {
		return "0.0.0.0"
	}
	defer conn.Close()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}
