// energon-hub keeps the AI job queue, hands jobs to idle GPU workers and
// serves the web UI.
//
//	energon-hub -listen :8090 -data /var/lib/energon
//	energon-hub -data /var/lib/energon worker add perceptor   # prints the worker's token
//	energon-hub -data /var/lib/energon client add alphatrion localhost/alphatrion-analyze:latest
//	                                                          # API client allowed to run that image; prints its token
//
// Environment:
//
//	ENERGON_OIDC_ISSUER         single sign-on provider, e.g. https://sso.example/realms/lab (Keycloak)
//	ENERGON_OIDC_CLIENT_ID      default "energon"
//	ENERGON_OIDC_CLIENT_SECRET
//	ENERGON_URL                 the hub's public URL (for the OIDC redirect), e.g. https://energon.example
//	ENERGON_USER_GROUP          default "energon-users": may submit jobs
//	ENERGON_ADMIN_GROUP         default "energon-admins": may also manage workers and any job
//	ENERGON_UI_PASSWORD         break-glass admin password (with OIDC), or the only login (without)
//	ENERGON_SECRET              signs session cookies; set it so sessions survive restarts
//
// With neither OIDC nor a password the UI is open to anyone who can reach it.
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata"

	"energon/internal/hub"
)

var version = "dev"

func main() {
	listen := flag.String("listen", ":8090", "address to listen on")
	data := flag.String("data", "data", "directory for the database and job files")
	leaseTTL := flag.Duration("lease-ttl", 90*time.Second, "requeue a job when its worker is silent this long")
	maxOut := flag.Int64("max-output-mb", 4096, "largest result upload per job")
	maxLog := flag.Int64("max-log-mb", 20, "largest log per job")
	downloads := flag.String("downloads", "", "optional directory served at /downloads/ (worker binaries for new machines)")
	llmImage := flag.String("llm-image", "docker.io/ollama/ollama:latest", "image for LLM prompt jobs")
	imgImage := flag.String("imagegen-image", "localhost/energon-imagegen:latest", "image for image-generation jobs")
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "usage: %[1]s [flags]\n       %[1]s [-data DIR] worker add|token NAME\n       %[1]s [-data DIR] client add NAME IMAGE... | client token|rm NAME | client list\n\nIMAGE is an image a client may run; end it with * for a prefix (localhost/alphatrion-*).\n\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if err := os.MkdirAll(*data, 0o750); err != nil {
		log.Fatal(err)
	}
	store, err := hub.OpenStore(filepath.Join(*data, "energon.db"))
	if err != nil {
		log.Fatal(err)
	}
	defer store.Close()

	if args := flag.Args(); len(args) > 0 {
		os.Exit(command(store, args))
	}

	pw := os.Getenv("ENERGON_UI_PASSWORD")
	oc, err := oidcFromEnv()
	if err != nil {
		log.Fatal(err)
	}
	if pw == "" && oc == nil {
		log.Print("WARNING: neither ENERGON_OIDC_ISSUER nor ENERGON_UI_PASSWORD is set; the web UI has no login")
	}
	srv, err := hub.New(hub.Config{
		DataDir: *data, LeaseTTL: *leaseTTL, OfflineAfter: 45 * time.Second,
		MaxOutputMB: *maxOut, MaxLogMB: *maxLog, UIPassword: pw, OIDC: oc, DownloadsDir: *downloads,
		LLMImage: *llmImage, ImageGenImage: *imgImage,
	}, store)
	if err != nil {
		log.Fatal(err)
	}
	go srv.Reaper()
	log.Printf("energon-hub %s listening on %s, data in %s", version, *listen, *data)
	hs := &http.Server{Addr: *listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(hs.ListenAndServe())
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func oidcFromEnv() (*hub.OIDCConfig, error) {
	iss := os.Getenv("ENERGON_OIDC_ISSUER")
	if iss == "" {
		return nil, nil
	}
	c := &hub.OIDCConfig{
		Issuer: iss, ClientID: envOr("ENERGON_OIDC_CLIENT_ID", "energon"), ClientSecret: os.Getenv("ENERGON_OIDC_CLIENT_SECRET"),
		BaseURL: os.Getenv("ENERGON_URL"), UserGroup: envOr("ENERGON_USER_GROUP", "energon-users"),
		AdminGroup: envOr("ENERGON_ADMIN_GROUP", "energon-admins"), GroupsClaim: envOr("ENERGON_OIDC_GROUPS_CLAIM", "groups"),
	}
	if c.BaseURL == "" || c.ClientSecret == "" {
		return nil, fmt.Errorf("ENERGON_OIDC_ISSUER needs ENERGON_URL and ENERGON_OIDC_CLIENT_SECRET too")
	}
	if os.Getenv("ENERGON_SECRET") == "" {
		log.Print("note: ENERGON_SECRET is not set; everyone must sign in again after a hub restart")
	}
	return c, nil
}

func command(store *hub.Store, args []string) int {
	if len(args) == 3 && args[0] == "worker" && (args[1] == "add" || args[1] == "token") {
		var tok string
		var err error
		if args[1] == "add" {
			tok, err = store.AddWorker(args[2])
		} else {
			tok, err = store.RotateToken(args[2])
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(tok)
		return 0
	}
	if len(args) >= 2 && args[0] == "client" {
		return clientCommand(store, args[1:])
	}
	flag.Usage()
	return 2
}

func clientCommand(store *hub.Store, args []string) int {
	var tok string
	var err error
	switch {
	case args[0] == "add" && len(args) >= 3:
		tok, err = store.AddClient(args[1], args[2:])
	case args[0] == "token" && len(args) == 2:
		tok, err = store.RotateClientToken(args[1])
	case args[0] == "rm" && len(args) == 2:
		err = store.DeleteClient(args[1])
	case args[0] == "list" && len(args) == 1:
		cs, lerr := store.Clients()
		for _, c := range cs {
			used := "never"
			if !c.LastUsed.IsZero() {
				used = c.LastUsed.Format(time.RFC3339)
			}
			fmt.Printf("%s\timages=%s\tlast used %s\n", c.Name, strings.Join(c.Images, ","), used)
		}
		err = lerr
	default:
		flag.Usage()
		return 2
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if tok != "" {
		fmt.Println(tok)
	}
	return 0
}
