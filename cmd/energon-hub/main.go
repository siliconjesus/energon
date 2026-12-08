// energon-hub keeps the AI job queue, hands jobs to idle GPU workers and
// serves the web UI.
//
//	energon-hub -listen :8090 -data /var/lib/energon
//	energon-hub -data /var/lib/energon worker add perceptor   # prints the worker's token
//
// Environment: ENERGON_UI_PASSWORD (web UI login; unset = no login),
// ENERGON_SECRET (keeps UI sessions across restarts).
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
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
		fmt.Fprintf(flag.CommandLine.Output(), "usage: %s [flags]\n       %s [-data DIR] worker add|token NAME\n\n", os.Args[0], os.Args[0])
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
	if pw == "" {
		log.Print("WARNING: ENERGON_UI_PASSWORD is not set; the web UI has no login")
	}
	srv, err := hub.New(hub.Config{
		DataDir: *data, LeaseTTL: *leaseTTL, OfflineAfter: 45 * time.Second,
		MaxOutputMB: *maxOut, MaxLogMB: *maxLog, UIPassword: pw, DownloadsDir: *downloads,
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
	flag.Usage()
	return 2
}
