package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/aaaSaZaN/gowave-node/internal/apiutil"
	"github.com/aaaSaZaN/gowave-node/internal/auth"
	"github.com/aaaSaZaN/gowave-node/internal/cli"
	"github.com/aaaSaZaN/gowave-node/internal/config"
	"github.com/aaaSaZaN/gowave-node/internal/handler"
	"github.com/aaaSaZaN/gowave-node/internal/internalapi"
	"github.com/aaaSaZaN/gowave-node/internal/lock"
	"github.com/aaaSaZaN/gowave-node/internal/logger"
	"github.com/aaaSaZaN/gowave-node/internal/plugin"
	"github.com/aaaSaZaN/gowave-node/internal/stats"
	"github.com/aaaSaZaN/gowave-node/internal/tlsutil"
	"github.com/aaaSaZaN/gowave-node/internal/updater"
	"github.com/aaaSaZaN/gowave-node/internal/xray"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

var AppVersion = "1.0.5"

func main() {
	config.LoadEnv()
	progName := filepath.Base(os.Args[0])
	if progName == "xlogs" {
		cli.RunLogsCLI("xray", os.Args[1:])
		return
	}
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "xlogs":
			cli.RunLogsCLI("xray", os.Args[2:])
			return
		case "logs", "nodelogs":
			cli.RunLogsCLI("node", os.Args[2:])
			return
		case "_finish-update":
			cleanup := func() {
				if exe, err := os.Executable(); err == nil && strings.HasPrefix(filepath.Base(exe), ".update-monitor-") {
					_ = os.Remove(exe)
				}
			}
			if len(os.Args) != 5 {
				cleanup()
				os.Exit(2)
			}
			pid, _ := strconv.Atoi(os.Args[4])
			err := cli.CompleteUpdate(os.Args[2], os.Args[3] == "true", pid)
			cleanup()
			if err != nil {
				log.Print(err)
				os.Exit(1)
			}
			return
		case "status":
			if len(os.Args) > 2 && os.Args[2] == "--wait-running" {
				if err := cli.WaitReady(false, 30*time.Second, 0); err != nil {
					log.Print(err)
					os.Exit(1)
				}
				return
			}
			if len(os.Args) > 2 && os.Args[2] == "--wait-ready" {
				if err := cli.WaitReady(true, 120*time.Second, 0); err != nil {
					log.Print(err)
					os.Exit(1)
				}
				return
			}
			cli.RunStatusCLI(AppVersion)
			return
		case "restart":
			cli.RunRestartCLI()
			return
		case "update", "--update":
			cli.RunUpdateCLI(AppVersion, os.Args[2:])
			return
		case "core":
			cli.RunCoreCLI(os.Args[2:])
			return
		case "geodata":
			if len(os.Args) != 3 || os.Args[2] != "update" {
				fmt.Println("Usage: gowave-node geodata update")
				return
			}
			if err := cli.UpdateGeodata(); err != nil {
				log.Print(err)
				os.Exit(1)
			}
			return
		case "version", "-v", "--version":
			fmt.Printf("gowave-node v%s\n", AppVersion)
			return
		case "help", "-h", "--help":
			fmt.Printf("Usage: %s [command]\n\nCommands:\n  status                   Show node status and Xray core info\n  restart                  Restart gowave-node service\n  logs  [-n lines] [-f]    View Node service logs\n  xlogs [-n lines] [-f]    View Xray core logs\n  update [--with-core]     Update gowave-node, optionally followed by Xray\n  core install [flags]     Install or update Xray core\n  core update              Update Xray using CUSTOM_CORE_URL or a release\n  geodata update           Refresh files configured by GEOIP_URL and GEOSITE_URL\n  version                  Show version\n", os.Args[0])
			return
		}
	}

	xrayRingBuffer := logger.NewRingBuffer(5000)
	nodeRingBuffer := logger.NewRingBuffer(5000)

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.SetOutput(io.MultiWriter(os.Stderr, nodeRingBuffer))
	log.Printf("[INIT] Starting gowave-node v%s...", AppVersion)

	cfg, err := config.LoadConfig()
	if err != nil {
		log.Fatalf("[FATAL] Failed to load configuration: %v", err)
	}

	if !lock.AcquireInstanceLock() {
		log.Fatal(lock.DuplicateInstanceMessage())
	}
	defer lock.ReleaseInstanceLock()

	processMgr := xray.NewProcessManager(cfg.XrayS6ServiceDir, cfg.XrayConfigPath, xrayRingBuffer)
	defer processMgr.CloseConfigSocket()
	xrayClient := xray.NewClient(cfg.XtlsApiSocketPath)
	defer xrayClient.Close()

	stateMgr := xray.NewStateManager()

	nftMgr := plugin.NewNftManager(cfg.NftablesLogging, cfg.NftablesAcceptReplyTraffic)
	defer func() {
		if nftMgr.IsAvailable() {
			if err := nftMgr.DeleteTable(); err != nil {
				log.Printf("[PLUGIN] shutdown: %v", err)
			}
		}
	}()
	pluginSvc := plugin.NewService(nftMgr)
	asnPath := os.Getenv("ASN_INDEX_PATH")
	if asnPath == "" {
		asnPath = "/usr/local/share/asn/asn-prefixes.zip"
	}
	pluginSvc.SetASNResolver(plugin.NewASNIndex(asnPath).Resolve)

	netPoller := stats.NewNetworkPoller()
	statsSvc := stats.NewStatsService(xrayClient, netPoller, pluginSvc)

	handlerSvc := handler.NewService(xrayClient, stateMgr, pluginSvc)

	xrayCtrl := xray.NewController(
		cfg,
		stateMgr,
		processMgr,
		xrayClient,
		pluginSvc,
		func() interface{} {
			return stats.GetSystemCombined(netPoller)
		}, AppVersion,
	)

	internalServer := internalapi.NewServer(cfg, stateMgr, pluginSvc, processMgr, xrayRingBuffer, nodeRingBuffer)
	if err := internalServer.Start(); err != nil {
		log.Fatalf("[FATAL] Internal socket server could not bind: %v", err)
	}
	defer internalServer.Stop()

	authMgr, err := auth.NewAuthManager(cfg)
	if err != nil {
		log.Fatalf("[FATAL] Failed to initialize JWT auth: %v", err)
	}

	tlsConfig, err := tlsutil.SetupServerTLS(cfg)
	if err != nil {
		log.Fatalf("[FATAL] Failed to setup mTLS configuration: %v", err)
	}

	r := newRouter(authMgr, xrayCtrl, statsSvc, handlerSvc, pluginSvc, stateMgr, processMgr, internalServer, xrayRingBuffer, nodeRingBuffer)

	addr := fmt.Sprintf(":%d", cfg.NodePort)
	server := &http.Server{
		Addr:              addr,
		Handler:           r,
		TLSConfig:         tlsConfig,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sysInfo := stats.GetSystemInfo()
	ver, _ := processMgr.GetCoreVersion()
	box := config.RenderBox(fmt.Sprintf("gowave-node v%s", AppVersion), []string{
		"Docs → https://aaasazan.github.io/gowave-docs/\nSource → https://github.com/aaaSaZaN/gowave-node",
		fmt.Sprintf("API Port: %d (mTLS TLSv1.3)", cfg.NodePort),
		fmt.Sprintf("Xray Core: v%s\nXray Path: %s", ver, processMgr.GetExecPath()),
		fmt.Sprintf("%dC, %s, %d MB RAM", sysInfo.CPUs, sysInfo.CPUModel, sysInfo.MemoryTotal/(1024*1024)),
		fmt.Sprintf("Kernel: %s %s %s", sysInfo.Release, sysInfo.Type, sysInfo.Platform),
		fmt.Sprintf("Network Interfaces: %v", sysInfo.NetworkInterfaces),
	}, 62, true)
	log.Println("\n" + box)

	go func() {
		log.Printf("[SERVER] Listening with mTLS on %s", addr)
		if err := server.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			log.Fatalf("[FATAL] Server error: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	log.Println("[SHUTDOWN] Shutting down gowave-node...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	_ = server.Shutdown(ctx)
	_ = processMgr.Stop()
	log.Println("[SHUTDOWN] gowave-node terminated cleanly.")
}

func writeJSON(w http.ResponseWriter, status int, data interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}

// validUpdateTarget accepts a release version for either binary. Only the core
// can come from a direct link: the node binary must match a published release.
func validUpdateTarget(kind, version, downloadURL string) bool {
	switch kind {
	case "core":
		return version != "" || downloadURL != ""
	case "node":
		return version != ""
	}
	return false
}

func requestTimeout(timeout time.Duration) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), timeout)
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			defer func() {
				cancel()
				if ctx.Err() == context.DeadlineExceeded && ww.Status() == 0 {
					ww.WriteHeader(http.StatusGatewayTimeout)
				}
			}()
			next.ServeHTTP(ww, r.WithContext(ctx))
		})
	}
}

func newRouter(authMgr *auth.AuthManager, xrayCtrl *xray.Controller, statsSvc *stats.StatsService, handlerSvc *handler.Service, pluginSvc *plugin.Service, stateMgr *xray.StateManager, processMgr *xray.ProcessManager, internalServer *internalapi.Server, xrayRingBuffer, nodeRingBuffer *logger.RingBuffer) chi.Router {
	r := chi.NewRouter()
	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)
	r.Use(requestTimeout(60 * time.Second))
	r.Use(apiutil.Decompress)

	r.Route("/node", func(r chi.Router) {
		r.Use(authMgr.JWTMiddleware)

		r.Get("/logs", func(w http.ResponseWriter, req *http.Request) {
			logType := req.URL.Query().Get("type")
			if logType == "" {
				logType = "xray"
			}
			linesStr := req.URL.Query().Get("lines")
			lines := 500
			if l, err := strconv.Atoi(linesStr); err == nil && l > 0 {
				lines = l
			}

			var logs []string
			if logType == "node" {
				logs = nodeRingBuffer.GetLines(lines)
			} else {
				if xrayRingBuffer.Size() > 0 {
					logs = xrayRingBuffer.GetLines(lines)
				} else {
					logs = processMgr.TailLog(lines)
				}
			}
			if logs == nil {
				logs = []string{}
			}

			writeJSON(w, http.StatusOK, map[string]interface{}{
				"response": map[string]interface{}{
					"logs": logs,
				},
			})
		})

		r.Get("/updates/check", func(w http.ResponseWriter, req *http.Request) {
			repo := req.URL.Query().Get("repo")
			if repo == "" {
				repo = updater.NodeRepository
			}
			releases, err := updater.FetchReleases(repo)
			if err != nil {
				writeJSON(w, http.StatusOK, map[string]interface{}{
					"response": map[string]interface{}{
						"error": err.Error(),
					},
				})
				return
			}
			var latestRelease *updater.ReleaseInfo
			var latestPrerelease *updater.ReleaseInfo
			for _, rel := range releases {
				if rel.Prerelease && latestPrerelease == nil {
					temp := rel
					latestPrerelease = &temp
				} else if !rel.Prerelease && latestRelease == nil {
					temp := rel
					latestRelease = &temp
				}
			}
			coreVer, _ := processMgr.GetCoreVersion()
			writeJSON(w, http.StatusOK, map[string]interface{}{
				"response": updater.CheckResult{
					CurrentVersion:   AppVersion,
					LatestRelease:    latestRelease,
					LatestPrerelease: latestPrerelease,
					AllReleases:      releases,
					Architecture:     updater.GetCurrentArch(),
					OS:               updater.GetCurrentOS(),
					CurrentCoreVer:   coreVer,
				},
			})
		})

		r.Post("/updates/apply", func(w http.ResponseWriter, req *http.Request) {
			stateMgr.Operation.Lock()
			defer stateMgr.Operation.Unlock()
			var body struct {
				Type        string `json:"type"`
				Repo        string `json:"repo"`
				Version     string `json:"version"`
				DownloadURL string `json:"downloadUrl"`
			}
			if err := apiutil.Decode(req, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": "invalid body"})
				return
			}

			if !validUpdateTarget(body.Type, body.Version, body.DownloadURL) {
				writeJSON(w, 400, map[string]string{"error": "type (node/core) and version are required; a core may use downloadUrl instead of version"})
				return
			}
			repo := body.Repo
			targetBinary := "gowave-node"
			destPath, _ := os.Executable()
			if destPath == "" {
				destPath = "/usr/local/bin/gowave-node"
			}
			destPath, _ = filepath.EvalSymlinks(destPath)

			if body.Type == "core" {
				if processMgr.HasLocalCoreOverride() {
					writeJSON(w, http.StatusConflict, map[string]string{"error": "Xray core is managed locally"})
					return
				}
				targetBinary = "rw-core"
				destPath = processMgr.GetExecPath()
				if destPath == "" {
					if exe, err := os.Executable(); err == nil {
						destPath = filepath.Join(filepath.Dir(exe), "rw-core")
					} else {
						destPath = "./rw-core"
					}
				}
				if repo == "" {
					repo = "XTLS/Xray-core"
				}
			} else if repo == "" {
				repo = updater.NodeRepository
			}

			var tmpPath, installedVersion string
			if body.Type == "core" && body.DownloadURL != "" {
				// A direct link has no release digest: trust rests on the
				// HTTPS source and ValidateCoreBinary below.
				var err error
				if tmpPath, err = updater.DownloadAndSaveBinary(body.DownloadURL, targetBinary); err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
					return
				}
				installedVersion = "custom"
			} else {
				exact, err := updater.FetchRelease(repo, body.Version)
				if err != nil {
					writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
					return
				}
				chosenRelease := &exact

				asset, err := updater.MatchAsset(chosenRelease.Assets, updater.GetCurrentOS(), updater.AssetArch(), targetBinary)
				if err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
					return
				}

				tmpPath, err = updater.DownloadReleaseBinary(*chosenRelease, *asset, targetBinary)
				if err != nil {
					writeJSON(w, http.StatusInternalServerError, map[string]interface{}{"error": err.Error()})
					return
				}
				installedVersion = chosenRelease.TagName
			}

			defer os.Remove(tmpPath)
			if body.Type == "core" {
				if err := updater.ValidateCoreBinary(tmpPath); err != nil {
					_ = os.Remove(tmpPath)
					writeJSON(w, http.StatusBadRequest, map[string]interface{}{"error": err.Error()})
					return
				}
			}

			if body.Type != "core" {
				if err := updater.ValidateNodeBinary(tmpPath); err != nil {
					os.Remove(tmpPath)
					writeJSON(w, 400, map[string]string{"error": err.Error()})
					return
				}
			}
			if err := req.Context().Err(); err != nil {
				writeJSON(w, 408, map[string]string{"error": err.Error()})
				return
			}
			unlock, err := updater.LockTarget(destPath)
			if err != nil {
				writeJSON(w, 409, map[string]string{"error": err.Error()})
				return
			}
			defer unlock()
			var installErr error
			if body.Type == "core" {
				installErr = updater.InstallStockCore(tmpPath, destPath)
			} else {
				installErr = updater.Backup(destPath, ".previous")
				if installErr == nil {
					installErr = updater.AtomicReplace(tmpPath, destPath)
				}
			}
			if installErr != nil {
				writeJSON(w, 500, map[string]string{"error": installErr.Error()})
				return
			}

			if err := updater.ScheduleRestart(destPath, processMgr.GetStatus().Up); err != nil {
				_ = updater.Rollback(destPath)
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}

			writeJSON(w, http.StatusOK, map[string]interface{}{
				"response": map[string]interface{}{
					"success": true,
					"version": installedVersion,
				},
			})
		})

		r.Route("/xray", func(r chi.Router) {
			r.Post("/start", xrayCtrl.HandleStart)
			r.Get("/stop", xrayCtrl.HandleStop)
			r.Get("/node-health-check", xrayCtrl.HandleHealthCheck)
			r.Get("/healthcheck", xrayCtrl.HandleHealthCheck)
			r.Get("/version", xrayCtrl.HandleVersion)
		})
		r.Get("/version", xrayCtrl.HandleVersion)

		r.Route("/stats", func(r chi.Router) {
			r.Post("/get-user-online-status", statsSvc.HandleGetUserOnlineStatus)
			r.Get("/get-system-stats", statsSvc.HandleGetSystemStats)
			r.Post("/get-users-stats", statsSvc.HandleGetUsersStats)
			r.Post("/get-inbound-stats", statsSvc.HandleGetInboundStats)
			r.Post("/get-outbound-stats", statsSvc.HandleGetOutboundStats)
			r.Post("/get-all-inbounds-stats", statsSvc.HandleGetAllInboundsStats)
			r.Post("/get-all-outbounds-stats", statsSvc.HandleGetAllOutboundsStats)
			r.Post("/get-combined-stats", statsSvc.HandleGetCombinedStats)
			r.Post("/get-user-ip-list", statsSvc.HandleGetUserIPList)
			r.Get("/get-users-ip-list", statsSvc.HandleGetUsersIPList)
			r.Post("/get-geocheck", statsSvc.HandleGetGeocheck)
		})

		r.Route("/handler", func(r chi.Router) {
			r.Post("/add-user", handlerSvc.HandleAddUser)
			r.Post("/remove-user", handlerSvc.HandleRemoveUser)
			r.Post("/add-users", handlerSvc.HandleAddUsers)
			r.Post("/remove-users", handlerSvc.HandleRemoveUsers)
			r.Post("/drop-users-connections", handlerSvc.HandleDropUsersConnections)
			r.Post("/drop-ips", handlerSvc.HandleDropIPs)
		})

		r.Route("/plugin", func(r chi.Router) {
			r.Post("/sync", func(w http.ResponseWriter, req *http.Request) {
				stateMgr.Operation.Lock()
				defer stateMgr.Operation.Unlock()
				_, _, _, beforeRevision := pluginSvc.TorrentConfig()
				var body plugin.SyncRequest
				if err := apiutil.Decode(req, &body); err != nil {
					apiutil.Error(w, req, 400, "E000", err)
					return
				}
				accepted := pluginSvc.Sync(body)
				_, _, _, revision := pluginSvc.TorrentConfig()
				if accepted && revision != beforeRevision {
					xrayCtrl.Invalidate()
				}
				writeJSON(w, 200, map[string]interface{}{"response": map[string]bool{"accepted": accepted}})
			})
			r.Post("/torrent-blocker/collect", pluginSvc.HandleCollectReports)
			r.Post("/nftables/block-ips", pluginSvc.HandleBlockIPs)
			r.Post("/nftables/unblock-ips", pluginSvc.HandleUnblockIPs)
			r.Post("/nftables/recreate-tables", pluginSvc.HandleRecreateTables)
		})
	})

	r.Route("/internal", func(r chi.Router) {
		r.Use(authMgr.InternalTokenMiddleware)
		r.Get("/get-config", func(w http.ResponseWriter, req *http.Request) {
			cfg := stateMgr.GetXrayConfig()
			if cfg == nil {
				cfg = make(map[string]interface{})
			}
			writeJSON(w, http.StatusOK, cfg)
		})
		r.Post("/webhook", internalServer.HandleWebhook)
	})

	return r
}
