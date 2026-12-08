// energon-worker runs on each GPU machine. It takes jobs from the energon hub
// only while nobody is using the machine, and pauses or hands back a job as
// soon as someone is.
//
//	energon-worker [-config FILE]           run
//	energon-worker [-config FILE] status    show what the idle detector sees
//	energon-worker [-config FILE] hold      take no jobs (and pause a running one) until release
//	energon-worker [-config FILE] release
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"

	"energon/internal/worker"
)

var version = "dev"

func main() {
	cfgPath := flag.String("config", worker.DefaultConfigPath(), "config file")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg, err := worker.LoadConfig(*cfgPath)
	cmd := flag.Arg(0)
	if err != nil && !(cmd == "status" && os.IsNotExist(err)) {
		fatal(err)
	}
	switch cmd {
	case "status":
		fmt.Print(worker.Status(cfg))
		return
	case "hold":
		if err := os.WriteFile(cfg.HoldFile, nil, 0o644); err != nil {
			fatal(err)
		}
		fmt.Println("held: no new jobs; a running job pauses, then goes back to the queue")
		return
	case "release":
		if err := os.Remove(cfg.HoldFile); err != nil && !os.IsNotExist(err) {
			fatal(err)
		}
		fmt.Println("released")
		return
	case "":
	default:
		fatal(fmt.Errorf("unknown command %q (status, hold, release)", cmd))
	}

	if cfg.LogFile != "" {
		if st, err := os.Stat(cfg.LogFile); err == nil && st.Size() > 10<<20 {
			_ = os.Rename(cfg.LogFile, cfg.LogFile+".old")
		}
		f, err := os.OpenFile(cfg.LogFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			fatal(err)
		}
		defer f.Close()
		log.SetOutput(io.MultiWriter(f, os.Stderr))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := worker.New(cfg, version).Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
	log.Print("stopped")
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "energon-worker:", err)
	os.Exit(1)
}
