package cli

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"ok-gobot/internal/config"
	"ok-gobot/internal/control"
	"ok-gobot/web"
)

func newWebCommand(cfg *config.Config) *cobra.Command {
	var (
		addr      string
		noBrowser bool
	)

	cmd := &cobra.Command{
		Use:   "web",
		Short: "Launch the web UI",
		Long:  "Start an HTTP server serving the ok-gobot web UI and open it in the default browser.",
		RunE: func(cmd *cobra.Command, args []string) error {
			if cfg.Control.WebUIPort < 1 || cfg.Control.WebUIPort > 65535 {
				return fmt.Errorf("set control.web_ui_port to a port between 1 and 65535 to launch the web UI")
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil || (host != "127.0.0.1" && host != "localhost") {
				return fmt.Errorf("web UI must listen on 127.0.0.1 or localhost with an explicit port")
			}
			if port != strconv.Itoa(cfg.Control.WebUIPort) {
				return fmt.Errorf("web UI address must use the port configured in control.web_ui_port (%d)", cfg.Control.WebUIPort)
			}
			token, err := control.ResolveToken(cfg.Control.Token, cfg.ConfigPath, false)
			if err != nil {
				return fmt.Errorf("read control token (start the control server first): %w", err)
			}
			listener, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			defer listener.Close()
			addr = listener.Addr().String()
			origin := "http://" + addr
			ticket := rand.Text()
			// Inject the control server port so the JS connects to the
			// correct WebSocket regardless of which port serves the web UI.
			controlPort := cfg.Control.Port
			if controlPort == 0 {
				controlPort = 8787
			}
			html := strings.Replace(string(web.IndexHTML),
				"</head>",
				fmt.Sprintf("<script>window.CONTROL_PORT=%d;</script></head>", controlPort),
				1)

			mux := http.NewServeMux()
			mux.HandleFunc("POST /api/control-token", controlTokenHandler(origin, ticket, token))
			mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Referrer-Policy", "no-referrer")
				w.Write([]byte(html))
			})
			mux.HandleFunc("GET /api/models", func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				models := cfg.Models
				if models == nil {
					models = []string{}
				}
				json.NewEncoder(w).Encode(models)
			})

			srv := &http.Server{Addr: addr, Handler: mux}

			// Graceful shutdown on SIGINT/SIGTERM.
			sigCh := make(chan os.Signal, 1)
			quit := make(chan struct{})
			signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
			go func() {
				select {
				case <-sigCh:
					log.Println("[web] shutting down...")
					ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					srv.Shutdown(ctx) //nolint:errcheck
				case <-quit:
				}
				signal.Stop(sigCh)
			}()

			log.Printf("[web] starting server on %s", origin)
			launchURL := origin + "/#" + ticket

			if noBrowser {
				fmt.Fprintln(cmd.OutOrStdout(), launchURL)
			} else if err := openBrowser(launchURL); err != nil {
				fmt.Fprintln(cmd.OutOrStdout(), launchURL)
			}

			err = srv.Serve(listener)
			close(quit) // unblock signal goroutine if server exited on its own
			if err != nil && err != http.ErrServerClosed {
				return err
			}
			return nil
		},
	}

	cmd.Flags().StringVar(&addr, "addr", net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.Control.WebUIPort)), "HTTP listen address on control.web_ui_port")
	cmd.Flags().BoolVar(&noBrowser, "no-browser", false, "don't open browser automatically")

	return cmd
}

func controlTokenHandler(origin, ticket, token string) http.HandlerFunc {
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Host != strings.TrimPrefix(origin, "http://") || r.Header.Get("Origin") != origin {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if ticket == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+ticket)) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		ticket = ""
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(token)
	}
}
