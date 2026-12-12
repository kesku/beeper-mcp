// Command beeper-mcp connects an MCP client to the owner's bridged Beeper
// chats, with draft-then-send guardrails.
package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/kesku/beeper-mcp/internal/beeper"
	"github.com/kesku/beeper-mcp/internal/bridge"
	"github.com/kesku/beeper-mcp/internal/config"

	"github.com/rs/zerolog"
)

func main() {
	level := zerolog.InfoLevel
	if os.Getenv("LOG_LEVEL") == "debug" {
		level = zerolog.DebugLevel
	}
	log := zerolog.New(os.Stderr).With().Timestamp().Logger().Level(level)
	zerolog.DefaultContextLogger = &log
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cmd, log, net.Listen); err != nil {
		log.Error().Err(err).Msg("exiting")
		os.Exit(1)
	}
}

func run(ctx context.Context, cmd string, log zerolog.Logger, listen func(network, addr string) (net.Listener, error)) error {
	switch cmd {
	case "serve":
		return serve(ctx, log, listen)
	case "verify":
		return verify(ctx, log)
	case "verify-device":
		return verifyDevice(ctx, log)
	case "hash-owner-key":
		k := strings.TrimSpace(string(readStdin()))
		if len(k) < 12 {
			return errors.New("owner key must be at least 12 characters")
		}
		fmt.Println(bridge.HashSecret(k))
		return nil
	default:
		return fmt.Errorf("unknown command %q (serve, verify, verify-device, hash-owner-key)", cmd)
	}
}

func readStdin() []byte {
	buf := make([]byte, 0, 256)
	tmp := make([]byte, 256)
	for {
		n, err := os.Stdin.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil || len(buf) > 4096 {
			return buf
		}
	}
}

// Stop the service before verification so both processes cannot use the crypto store at once.
func verify(ctx context.Context, log zerolog.Logger) error {
	cfg := config.LoadRuntime()
	key := strings.TrimSpace(string(readStdin()))
	if key == "" {
		return errors.New("recovery key expected on stdin")
	}
	_, m, err := openBridge(ctx, cfg, log)
	if err != nil {
		return err
	}
	n, err := m.Verify(ctx, key)
	if err != nil {
		return err
	}
	fmt.Printf("device cross-signed; key backup holds %d room keys (imported)\n", n)
	return nil
}

func serve(ctx context.Context, log zerolog.Logger, listen func(network, addr string) (net.Listener, error)) error {
	cfg, err := config.LoadServer()
	if err != nil {
		return err
	}
	store, m, err := openBridge(ctx, cfg.Runtime, log)
	if err != nil {
		return err
	}
	tools := &bridge.Tools{Store: store, M: m, Networks: cfg.Networks, Limits: bridge.DefaultLimits(cfg.StateDir), Now: time.Now}
	handler := bridge.Handler(bridge.HTTPConfig{
		Base: cfg.Base, OwnerKeyHash: cfg.OwnerKeyHash, RedirectHosts: cfg.RedirectHosts,
		StatsTokenHash: cfg.StatsHash, ControlTokenHash: cfg.ControlHash,
	}, tools, m.Ready)
	go m.Run(ctx)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Hour):
				store.PurgeExpired()
			}
		}
	}()
	ln, err := listen("tcp", cfg.Bind)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 90 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info().Str("bind", cfg.Bind).Strs("networks", cfg.Networks).Msg("listening")
	if err = srv.Serve(ln); errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func openBridge(ctx context.Context, cfg config.Runtime, log zerolog.Logger) (*bridge.Store, *beeper.Matrix, error) {
	store, err := bridge.OpenStore(filepath.Join(cfg.StateDir, "beeper-mcp.db"))
	if err != nil {
		return nil, nil, err
	}
	matrix, err := beeper.Open(ctx, cfg.StateDir, cfg.CredsDir, cfg.Networks, store, log)
	if err != nil {
		return nil, nil, err
	}
	return store, matrix, nil
}

func verifyDevice(ctx context.Context, log zerolog.Logger) error {
	_, matrix, err := openBridge(ctx, config.LoadRuntime(), log)
	if err != nil {
		return err
	}
	return matrix.VerifyDevice(ctx)
}
