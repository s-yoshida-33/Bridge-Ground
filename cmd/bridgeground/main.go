package main

//go:generate goversioninfo -64 -icon=../../src/assets/icon.ico

import (
	"bridge-ground/internal/config"
	"bridge-ground/internal/db"
	"bridge-ground/internal/logging"
	"bridge-ground/internal/lorca"
	"bridge-ground/internal/portal"
	"bridge-ground/internal/server"
	appSync "bridge-ground/internal/sync"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/getlantern/systray"
)

// Globals
var (
	globalCfg *config.Config
	syncMgr   *appSync.Manager
	dbMgr     *db.Manager
	srv       *server.Server
	ui        lorca.UI
	uiOpening bool // true while openUI is starting a window; guarded by uiMutex
	uiMutex   sync.Mutex
)

func main() {
	logging.CleanupOldLogs(30)
	if err := logging.Init(); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to initialize logging: %v\n", err)
	}
	defer logging.Close()

	logging.Info("SYSTEM", fmt.Sprintf("Starting BridgeGround v%s", config.Version))

	// 1. Load Config
	var err error
	globalCfg, err = config.LoadConfig()
	if err != nil {
		logging.Warn("CONFIG", fmt.Sprintf("Failed to load config: %v — using defaults", err))
	} else {
		logging.Info("CONFIG", "Config loaded successfully")
	}

	// Ensure Task Scheduler entry reflects the current config on every startup.
	if globalCfg.SystemSettings.RunOnStartup {
		if err := updateStartupRegistry(true); err != nil {
			logging.Warn("STARTUP", fmt.Sprintf("Failed to register autostart task: %v", err))
		} else {
			logging.Info("STARTUP", "Autostart task registered")
		}
	}

	// 2. Initialize Managers
	dbMgr = db.NewManager()
	if err := dbMgr.Connect(); err != nil {
		logging.Fatal("DB", fmt.Sprintf("Failed to connect to database: %v", err))
		log.Fatalf("Failed to connect to database: %v", err)
	}
	defer dbMgr.Close()
	logging.Info("DB", "Database connected")

	// Create tables up front: registered_apps must exist before the AppRegistry
	// loads from DB, even on devices that never run a data sync.
	if err := dbMgr.InitializeSchema(); err != nil {
		logging.Error("DB", fmt.Sprintf("Failed to initialize schema: %v", err))
	}

	syncMgr = appSync.NewManager(globalCfg, dbMgr)

	// 3. Start HTTP Server (Goroutine)
	srv = server.NewServer(globalCfg, dbMgr)
	srv.AppVersion = config.Version
	if exePath, err := os.Executable(); err == nil {
		srv.BaseDir = filepath.Dir(exePath)
	}
	srv.SaveConfigFunc = func(newCfg config.Config) error {
		if err := config.SaveConfig(&newCfg); err != nil {
			return err
		}
		if err := updateStartupRegistry(newCfg.SystemSettings.RunOnStartup); err != nil {
			logging.Warn("CONFIG", fmt.Sprintf("Failed to update startup registry: %v", err))
		}
		*globalCfg = newCfg
		logging.Info("CONFIG", "Config saved via browser UI")
		return nil
	}
	srv.StartSyncFunc = func() (bool, string) {
		logging.Info("SYNC", "Manual sync started via browser UI")
		_, err := syncMgr.StartSync()
		if err != nil {
			logging.Error("SYNC", fmt.Sprintf("Manual sync failed: %v", err))
			return false, err.Error()
		}
		logging.Info("SYNC", "Manual sync completed")
		return true, ""
	}
	srv.RestartFunc = restartSelf
	srv.QuitFunc = func() { quitApp("settings page") }
	go func() {
		srv.Start()
	}()
	logging.Info("SERVER", fmt.Sprintf("HTTP server starting on port %d", globalCfg.ServerSettings.Port))

	// 4. Start Portal CMS Integration
	portalMgr := portal.NewManager(globalCfg, srv.Apps, config.SaveConfig)
	go portalMgr.Start()
	logging.Info("PORTAL", "Portal CMS manager started")

	// 5. Setup Progress Callback (Thread-safe)
	syncMgr.SetProgressCallback(func(p appSync.SyncProgress) {
		b, _ := json.Marshal(p)
		jsCode := fmt.Sprintf("if(window.dispatchSyncProgress) window.dispatchSyncProgress(%s)", string(b))
		uiMutex.Lock()
		if ui != nil {
			_ = ui.Eval(jsCode)
		}
		uiMutex.Unlock()
		srv.BroadcastEvent("sync_progress", p)
	})

	syncMgr.SetDataUpdateCallback(func(dataType string) {
		logging.Info("SSE", fmt.Sprintf("Broadcasting %s update to SSE clients", dataType))
		srv.BroadcastEvent(dataType, map[string]interface{}{
			"action":    "updated",
			"timestamp": time.Now().Format(time.RFC3339),
		})
	})

	// 6. Auto Sync Logic
	if globalCfg.SyncSettings.SyncOnStartup {
		go func() {
			time.Sleep(3 * time.Second)
			logging.Info("SYNC", "Starting startup sync")
			syncMgr.StartSync()
		}()
	}

	if globalCfg.SyncSettings.AutoSyncEnabled {
		logging.Info("SYNC", fmt.Sprintf("Auto-sync enabled, interval: %d minutes", globalCfg.SyncSettings.SyncIntervalMinutes))
		go func() {
			ticker := time.NewTicker(time.Duration(globalCfg.SyncSettings.SyncIntervalMinutes) * time.Minute)
			for range ticker.C {
				logging.Info("SYNC", "Starting scheduled sync")
				syncMgr.StartSync()
			}
		}()
	}

	// 7. Start System Tray (Blocking)
	systray.Run(onReady, onExit)
}

func onReady() {
	iconLoaded := false
	if exePath, err := os.Executable(); err == nil {
		iconPath := filepath.Join(filepath.Dir(exePath), "src", "assets", "icon.ico")
		if iconData, err := os.ReadFile(iconPath); err == nil {
			systray.SetIcon(iconData)
			iconLoaded = true
		}
	}
	if !iconLoaded {
		systray.SetTitle("BG")
	}

	systray.SetTooltip("BridgeGround Server")

	mOpen := systray.AddMenuItem("設定画面を開く", "設定画面を表示します")
	mQuit := systray.AddMenuItem("終了", "アプリケーションを終了します")

	go func() {
		for {
			select {
			case <-mOpen.ClickedCh:
				openUI()
			case <-mQuit.ClickedCh:
				quitApp("system tray")
			}
		}
	}()

	if !globalCfg.SystemSettings.StartHidden {
		openUI()
	}
}

// quitApp は、アプリを終了する。システムトレイ・WEB設定画面の「終了」は、どちらもここを通る（Issue #22）。
func quitApp(via string) {
	logging.Info("SYSTEM", "Quit requested via "+via)
	systray.Quit()
}

func onExit() {
	logging.Info("SYSTEM", "BridgeGround shutting down")
	uiMutex.Lock()
	if ui != nil {
		ui.Close()
	}
	uiMutex.Unlock()
}

// openUI opens the settings window. uiMutex is not held while the browser
// starts or the server is polled, so ui.Eval callers (sync progress) are not
// blocked for the duration; uiOpening prevents concurrent opens instead.
func openUI() {
	uiMutex.Lock()
	if ui != nil || uiOpening {
		uiMutex.Unlock()
		return
	}
	uiOpening = true
	uiMutex.Unlock()
	defer func() {
		uiMutex.Lock()
		uiOpening = false
		uiMutex.Unlock()
	}()

	port := globalCfg.ServerSettings.Port
	url := fmt.Sprintf("http://localhost:%d/index.html", port)

	newUI, err := startLorca()
	if err != nil {
		logging.Error("UI", fmt.Sprintf("Failed to start settings window, opening %s in the default browser instead: %v", url, err))
		openInDefaultBrowser(url)
		return
	}

	newUI.Bind("go_getConfig", func() *config.Config {
		return globalCfg
	})

	newUI.Bind("go_getAppVersion", func() string {
		return config.Version
	})

	newUI.Bind("go_saveConfig", func(newCfg config.Config) error {
		// Preserve password when UI sends empty string (masked/non-edit state).
		if newCfg.APISettings.Password == "" {
			newCfg.APISettings.Password = globalCfg.APISettings.Password
		}
		if err := config.SaveConfig(&newCfg); err != nil {
			return err
		}
		if err := updateStartupRegistry(newCfg.SystemSettings.RunOnStartup); err != nil {
			logging.Warn("CONFIG", fmt.Sprintf("Failed to update startup registry: %v", err))
		}
		*globalCfg = newCfg
		logging.Info("CONFIG", "Config saved")
		return nil
	})

	newUI.Bind("go_startManualSync", func() map[string]interface{} {
		logging.Info("SYNC", "Manual sync started via UI")
		_, err := syncMgr.StartSync()
		if err != nil {
			logging.Error("SYNC", fmt.Sprintf("Manual sync failed: %v", err))
			return map[string]interface{}{"success": false, "message": err.Error()}
		}
		logging.Info("SYNC", "Manual sync completed")
		return map[string]interface{}{"success": true}
	})

	newUI.Bind("go_getDataCounts", func() *db.DataCounts {
		counts, _ := dbMgr.GetDataCounts()
		return counts
	})

	newUI.Bind("go_clearPortalDevice", func(appName, hostname string) error {
		for i, d := range globalCfg.PortalSettings.Devices {
			if d.AppName == appName && d.Hostname == hostname {
				globalCfg.PortalSettings.Devices[i].DeviceID = ""
				globalCfg.PortalSettings.Devices[i].DeviceToken = ""
				if err := config.SaveConfig(globalCfg); err != nil {
					return err
				}
				logging.Info("PORTAL", fmt.Sprintf("Cleared device credentials: %s/%s", appName, hostname))
				return nil
			}
		}
		return fmt.Errorf("device not found: %s/%s", appName, hostname)
	})

	newUI.Bind("go_restartApp", func() error {
		return restartSelf()
	})

	newUI.Bind("go_quitApp", func() {
		go func() {
			time.Sleep(200 * time.Millisecond)
			quitApp("settings window")
		}()
	})

	if !waitForServer(url, 10*time.Second) {
		logging.Warn("SERVER", fmt.Sprintf("Server did not respond within timeout at %s", url))
	}

	newUI.Load(url)
	logging.Info("UI", fmt.Sprintf("UI window opened: %s", url))

	uiMutex.Lock()
	ui = newUI
	uiMutex.Unlock()

	go func(u lorca.UI) {
		<-u.Done()
		uiMutex.Lock()
		if ui == u {
			ui = nil
		}
		uiMutex.Unlock()
		logging.Info("UI", "UI window closed")
	}(newUI)
}

const (
	lorcaStartAttempts   = 2
	lorcaStartRetryDelay = 2 * time.Second
)

// startLorca launches the browser window, retrying once on failure. Edge
// relaunching itself (formerly an EOF failure) is handled inside
// internal/lorca, and each attempt may wait up to its DevTools timeout, so
// attempts are kept low before falling back to the default browser.
func startLorca() (lorca.UI, error) {
	var err error
	for attempt := 1; attempt <= lorcaStartAttempts; attempt++ {
		var u lorca.UI
		u, err = lorca.New("data:text/html,<h1>Loading BridgeGround...</h1>", "", 1000, 800, "--remote-allow-origins=*")
		if err == nil {
			return u, nil
		}
		logging.Warn("UI", fmt.Sprintf("Failed to start settings window (attempt %d/%d, browser=%q): %v",
			attempt, lorcaStartAttempts, lorca.ChromeExecutable(), err))
		if attempt < lorcaStartAttempts {
			time.Sleep(lorcaStartRetryDelay)
		}
	}
	return nil, err
}

// openInDefaultBrowser opens url with the user's default browser as a
// fallback when the Lorca window cannot be started.
func openInDefaultBrowser(url string) {
	if err := exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start(); err != nil {
		logging.Error("UI", fmt.Sprintf("Failed to open %s in the default browser: %v", url, err))
	}
}

func waitForServer(url string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url)
		if err == nil {
			resp.Body.Close()
			return true
		}
		time.Sleep(500 * time.Millisecond)
	}
	return false
}

func restartSelf() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	cmd := exec.Command(exe)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		return err
	}
	logging.Info("SYSTEM", "Restarting application")
	go func() {
		time.Sleep(300 * time.Millisecond)
		systray.Quit()
	}()
	return nil
}
