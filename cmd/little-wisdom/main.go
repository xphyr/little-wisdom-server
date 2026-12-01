// Command little-wisdom is a voice assistant server for Xiaozhi-protocol
// devices such as Coglet.
//
// Usage:
//
//	little-wisdom [serve] [-config config.json]
//	little-wisdom check-config [-config config.json]
//	little-wisdom admin-token [-config config.json]
//	little-wisdom version
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"little-wisdom-server/internal/app"
	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/config"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() {
	args := os.Args[1:]
	cmd := "serve"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	cfgPath := fs.String("config", envOr("LW_CONFIG", "config.json"), "path to the configuration file (env LW_CONFIG)")
	_ = fs.Parse(args)

	switch cmd {
	case "version":
		fmt.Println(version)
	case "check-config":
		cfg, err := config.Load(*cfgPath)
		if err == nil {
			_, err = app.BuildProviders(cfg, slog.Default())
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Println("configuration OK")
	case "admin-token":
		// Prints the admin token (creating it if needed). Handy in a
		// container image that has no shell.
		cfg, err := config.Load(*cfgPath)
		if err == nil {
			_, _, err = auth.LoadOrCreate(cfg.DataDir)
		}
		var b []byte
		if err == nil {
			b, err = os.ReadFile(auth.AdminTokenPath(cfg.DataDir))
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		fmt.Print(string(b))
	case "serve":
		if err := serve(*cfgPath); err != nil {
			fmt.Fprintln(os.Stderr, "error:", err)
			os.Exit(1)
		}
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (want serve, check-config, admin-token or version)\n", cmd)
		os.Exit(2)
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func newLogger(cfg *config.Config) *slog.Logger {
	var level slog.Level
	_ = level.UnmarshalText([]byte(cfg.Log.Level))
	opts := &slog.HandlerOptions{Level: level}
	if cfg.Log.Format == "json" {
		return slog.New(slog.NewJSONHandler(os.Stderr, opts))
	}
	return slog.New(slog.NewTextHandler(os.Stderr, opts))
}

func serve(cfgPath string) error {
	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	log := newLogger(cfg)
	slog.SetDefault(log)
	log.Info("starting little-wisdom", "version", version)

	prov, err := app.BuildProviders(cfg, log)
	if err != nil {
		return err
	}
	a, err := app.New(cfg, prov, log, version)
	if err != nil {
		return err
	}
	if a.AdminTokenCreated {
		log.Info("generated a new admin token", "file", auth.AdminTokenPath(cfg.DataDir))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	a.StartMCP(ctx)

	devSrv := &http.Server{
		Addr:              cfg.Server.Listen,
		Handler:           a.Device,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 << 10,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelDebug),
	}
	var adminSrv *http.Server
	if cfg.Admin.Listen != "" {
		adminSrv = &http.Server{
			Addr:              cfg.Admin.Listen,
			Handler:           a.Admin,
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			WriteTimeout:      30 * time.Second,
			MaxHeaderBytes:    16 << 10,
		}
	}

	errc := make(chan error, 2)
	go func() {
		log.Info("device listener", "addr", cfg.Server.Listen,
			"ota_url", strings.TrimRight(cfg.Server.PublicURL, "/")+cfg.Server.OTAPath)
		var err error
		if cfg.Server.TLSCert != "" {
			err = devSrv.ListenAndServeTLS(cfg.Server.TLSCert, cfg.Server.TLSKey)
		} else {
			err = devSrv.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("device listener: %w", err)
		}
	}()
	if adminSrv != nil {
		go func() {
			log.Info("admin listener", "addr", cfg.Admin.Listen)
			if err := adminSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errc <- fmt.Errorf("admin listener: %w", err)
			}
		}()
	}

	select {
	case <-ctx.Done():
		log.Info("shutting down")
	case err := <-errc:
		return err
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a.Shutdown(sctx)
	_ = devSrv.Shutdown(sctx)
	if adminSrv != nil {
		_ = adminSrv.Shutdown(sctx)
	}
	return nil
}
