// Command stowage serves the Container Registry Explorer web UI.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"stowage/internal/config"
	"stowage/internal/registry"
	"stowage/internal/server"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", envOr("STOWAGE_CONFIG", "/etc/stowage/config.yaml"), "path to config.yaml")
	port := flag.Int("port", 0, "listen port (overrides server.port)")
	showVer := flag.Bool("version", false, "print version and exit")
	flag.Parse()
	if *showVer {
		fmt.Println(version)
		return
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if *port != 0 {
		cfg.Server.Port = *port
	}
	if len(cfg.Registries) == 0 {
		log.Fatalf("config: no registries configured")
	}
	providers := map[string]registry.Provider{}
	for _, rc := range cfg.Registries {
		p, err := registry.New(rc)
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		providers[rc.ID] = p
		log.Printf("registry %q (%s) -> %s, allowDelete=%v", rc.ID, rc.Type, rc.URL, rc.AllowDelete)
	}
	if cfg.Auth.Mode == "none" && anyDelete(cfg) {
		log.Printf("WARNING: auth.mode is none and deletes are enabled; anyone who can reach this port can delete images")
	}
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.Server.Port),
		Handler:           server.New(cfg, providers).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       cfg.Server.ReadTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	log.Printf("stowage %s listening on %s (basePath %q)", version, srv.Addr, cfg.Server.BasePath)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}

func anyDelete(c *config.Config) bool {
	for _, r := range c.Registries {
		if r.AllowDelete {
			return true
		}
	}
	return false
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}
