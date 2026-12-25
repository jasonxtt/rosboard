package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/gzhttp"
	"github.com/klauspost/compress/gzip"
	"golang.org/x/term"

	"rosboard/internal/api"
	"rosboard/internal/auth"
	"rosboard/internal/buildinfo"
	"rosboard/internal/config"
	"rosboard/internal/diagnostics"
	"rosboard/internal/policyv2"
	"rosboard/internal/service"
	"rosboard/internal/store"
	"rosboard/internal/ui"
	"rosboard/internal/update"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		if err := json.NewEncoder(os.Stdout).Encode(buildinfo.Current()); err != nil {
			log.Fatal(err)
		}
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "supervise" {
		if err := runSupervisor(os.Args[2:]); err != nil {
			log.Fatal(err)
		}
		return
	}

	if len(os.Args) > 1 && os.Args[1] == "admin" {
		if err := runAdminCommand(os.Args[2:], terminalPasswordReader(os.Stdin, os.Stderr), auth.New); err != nil {
			log.Fatalf("admin command: %v", err)
		}
		return
	}

	configPath := flag.String("config", "", "Path to YAML config file")
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}

	if err := os.MkdirAll(cfg.DataDir, 0o755); err != nil {
		log.Fatalf("create data dir: %v", err)
	}

	storage, err := store.Open(cfg.DataDir)
	if err != nil {
		log.Fatalf("open store: %v", err)
	}
	defer storage.Close()

	assets, err := ui.Assets()
	if err != nil {
		log.Fatalf("load UI assets: %v", err)
	}

	logBuffer := diagnostics.NewLogBuffer(500, 64<<10)
	logger := log.New(io.MultiWriter(os.Stdout, logBuffer), "rosboard ", log.LstdFlags)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	manager, err := service.NewMonitorManager(cfg, storage, logger)
	if err != nil {
		log.Fatalf("open monitor stores: %v", err)
	}
	if !cfg.RouterOSConfigured() {
		logger.Print("routeros is not configured, serving setup UI")
	}

	executable, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	updatePaths, err := update.NewPaths(executable, cfg.Path, cfg.DataDir)
	if err != nil {
		log.Fatal(err)
	}
	updater := update.NewManager(ctx, updatePaths, buildinfo.Current(), cancel, logger)
	policyManager := policyv2.NewManager(logger)
	if err := assemblePolicyRuntimes(cfg, storage, manager, policyManager, updater.WaitForCommit); err != nil {
		log.Fatalf("assemble policy runtimes: %v", err)
	}
	apiServer := api.NewServerWithPolicyManager(cfg, manager, storage, assets, cancel, policyManager)
	apiServer.SetRuntimeSync(&api.RuntimeSync{
		SyncDevice: func(nextCfg config.Config, device config.DeviceConfig) error {
			if err := manager.ReconcileDevice(nextCfg, device); err != nil {
				return err
			}
			if err := syncDevicePolicyRuntime(device, storage, manager, policyManager, updater.WaitForCommit); err != nil {
				return err
			}
			if device.Enabled && !device.Archived {
				apiServer.StartContainerWorkersFor(device)
			}
			return nil
		},
		RemoveDevice: func(deviceID string) {
			manager.RemoveDevice(deviceID)
			policyManager.UnregisterApplier(deviceID)
		},
		SyncCollection: func(nextCfg config.Config) error {
			return manager.ReloadCollection(nextCfg)
		},
	})
	apiServer.SetDiagnosticLogSource(logBuffer)

	apiServer.SetUpdater(updater)

	// The dashboard polls large lists and is often opened over slow links; the
	// lowest level already removes most of the bytes.
	compress, err := gzhttp.NewWrapper(gzhttp.CompressionLevel(gzip.BestSpeed))
	if err != nil {
		log.Fatalf("init compression: %v", err)
	}
	server := &http.Server{
		Addr:              cfg.ListenAddress,
		Handler:           compress(apiServer),
		ReadHeaderTimeout: 5 * time.Second,
	}

	listener, err := net.Listen("tcp", cfg.ListenAddress)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	defer listener.Close()
	if err = ui.Validate(assets); err != nil {
		log.Fatalf("embedded assets: %v", err)
	}
	if err = update.AwaitActivation(); err != nil {
		log.Fatalf("activation: %v", err)
	}
	apiServer.StartContainerWorkers(ctx, updater.WaitForCommit)
	if manager != nil {
		go manager.Start(ctx)
	}
	go policyManager.Start(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer shutdownCancel()
		_ = server.Shutdown(shutdownCtx)
	}()

	logger.Printf("serving on %s using data dir %s", cfg.ListenAddress, filepath.Clean(cfg.DataDir))
	if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
		log.Printf("http server: %v", err)
	}
	cancel()
	<-stopped
}

type passwordReader func(prompt string) (string, error)

func terminalPasswordReader(input *os.File, output io.Writer) passwordReader {
	return func(prompt string) (string, error) {
		if !term.IsTerminal(int(input.Fd())) {
			return "", errors.New("password reset requires an interactive terminal")
		}
		if _, err := fmt.Fprint(output, prompt); err != nil {
			return "", err
		}
		payload, err := term.ReadPassword(int(input.Fd()))
		_, _ = fmt.Fprintln(output)
		if err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		return string(payload), nil
	}
}

func runAdminCommand(args []string, readPassword passwordReader, serviceFactory func(*store.Store) *auth.Service) error {
	if len(args) == 0 || args[0] != "reset-password" {
		return errors.New("usage: rosboard admin reset-password -config <path>")
	}
	flags := flag.NewFlagSet("admin reset-password", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	configPath := flags.String("config", "", "Path to YAML config file")
	if err := flags.Parse(args[1:]); err != nil {
		return errors.New("usage: rosboard admin reset-password -config <path>")
	}
	if flags.NArg() != 0 || strings.TrimSpace(*configPath) == "" {
		return errors.New("usage: rosboard admin reset-password -config <path>")
	}
	if _, err := os.Stat(*configPath); err != nil {
		return fmt.Errorf("open config: %w", err)
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return fmt.Errorf("load config: %w", err)
	}
	storage, err := store.Open(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer storage.Close()
	password, err := readPassword("New administrator password: ")
	if err != nil {
		return err
	}
	confirmation, err := readPassword("Confirm new password: ")
	if err != nil {
		return err
	}
	if err := serviceFactory(storage).ResetPassword(context.Background(), password, confirmation); err != nil {
		return err
	}
	fmt.Println("Administrator password reset; all sessions were revoked.")
	return nil
}

func runSupervisor(args []string) error {
	flags := flag.NewFlagSet("supervise", flag.ContinueOnError)
	binary := flags.String("binary", "/opt/rosboard/rosboard", "Managed executable")
	configPath := flags.String("config", "/opt/rosboard/config.yaml", "Configuration path")
	if err := flags.Parse(args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	paths, err := update.NewPaths(*binary, cfg.Path, cfg.DataDir)
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	if filepath.Clean(self) == paths.Binary {
		return errors.New("supervisor must use a separate executable copy")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return update.Supervise(ctx, paths, log.New(os.Stdout, "rosboard supervisor ", log.LstdFlags))
}
