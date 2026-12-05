package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/fim/odx/internal/mcpserver"
	"github.com/fim/odx/internal/writes"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpStdio runs `odx mcp`: an MCP server on stdin/stdout whose tools call a running gateway's HTTP API, for
// clients that start their servers as subprocesses (Claude Desktop, Claude Code's stdio form). The gateway's checks
// apply as for any other client. stdout carries only the protocol; diagnostics go to stderr.
func mcpStdio(args []string, gw string, stdin io.Reader, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fl.SetOutput(stderr)
	modeArg := fl.String("mcp", "read", "tools offered: read (read-only tools) or full (also the write tools of the classes the gateway allows)")
	gateway := fl.String("gateway", gw, "the odx gateway to call")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	mode, err := mcpserver.ParseMode(*modeArg)
	if err != nil {
		fmt.Fprintln(stderr, "odx mcp:", err)
		return 2
	}
	if mode == mcpserver.Off {
		fmt.Fprintln(stderr, "odx mcp: --mcp off leaves nothing to serve; use read or full")
		return 2
	}
	// Sweeps and profile transfers take up to minutes; the gateway bounds each operation itself.
	client := &http.Client{Timeout: 6 * time.Minute}
	base := strings.TrimRight(*gateway, "/")
	var opts []mcpserver.Option
	if mode == mcpserver.Full {
		allowed, err := gatewayWrites(client, base)
		if err != nil {
			fmt.Fprintln(stderr, "odx mcp: no write tool of any class is offered:", err)
		}
		opts = append(opts, mcpserver.WithWrites(allowed))
	}
	srv := mcpserver.New(client, base, mode, opts...)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	err = srv.Run(ctx, &mcp.IOTransport{Reader: io.NopCloser(stdin), Writer: nopWriteCloser{stdout}})
	if err != nil && !errors.Is(err, context.Canceled) { // the client closing stdin ends the session with nil
		slog.New(slog.NewTextHandler(stderr, nil)).Error("odx mcp", "err", err)
		return 1
	}
	return 0
}

// gatewayWrites asks the gateway which classes of writes it allows (its serve --writes), so the stdio server offers
// the write tools the gateway's own /mcp would. A gateway that cannot be asked, or does not say, allows none.
func gatewayWrites(client *http.Client, base string) (writes.Set, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/info", nil)
	if err != nil {
		return 0, err
	}
	res, err := client.Do(req)
	if err != nil {
		return 0, fmt.Errorf("the gateway at %s could not be asked which writes it allows: %w", base, err)
	}
	defer res.Body.Close()
	var info struct {
		Writes []writes.Class `json:"writes"`
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&info) != nil || info.Writes == nil {
		return 0, fmt.Errorf("the gateway at %s does not say which writes it allows (older than write classes?)", base)
	}
	return writes.Only(info.Writes...), nil
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }
