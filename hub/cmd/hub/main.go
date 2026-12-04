package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no zoneinfo; TZ sets the local day

	"dogwatch/hub/internal/app"
	"dogwatch/hub/internal/store"
)

const usage = `usage: hub <command> [flags]

commands:
  serve             run the hub
  healthcheck       exit 0 if the local hub answers /healthz
  backup            back up the database now, next to a running hub
  restore <backup>  replace the database with a backup; the hub must be stopped`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "serve":
		err = serve(args)
	case "healthcheck":
		err = healthcheck(args)
	case "backup":
		err = backup(args)
	case "restore":
		err = restore(args)
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "hub:", err)
		os.Exit(1)
	}
}

func dataFlag(fs *flag.FlagSet) *string {
	return fs.String("data", "/data", "data directory")
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", ":8080", "address to listen on")
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	release, err := store.Lock(*data)
	if err != nil {
		return err
	}
	defer release()
	st, err := store.Open(ctx, *data)
	if err != nil {
		return err
	}
	defer st.Close()
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	return app.Serve(ctx, ln, st)
}

func healthcheck(args []string) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	url := fs.String("url", "http://127.0.0.1:8080/healthz", "health endpoint")
	if err := fs.Parse(args); err != nil {
		return err
	}
	return app.CheckHealth(context.Background(), *url)
}

func backup(args []string) error {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	path, err := store.BackupNow(context.Background(), *data, time.Now())
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

func restore(args []string) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("usage: hub restore [-data DIR] <backup>")
	}
	release, err := store.Lock(*data)
	if errors.Is(err, store.ErrLocked) {
		return errors.New("the hub is running; stop it first")
	}
	if err != nil {
		return err
	}
	defer release()
	if err := store.Restore(context.Background(), *data, fs.Arg(0)); err != nil {
		return err
	}
	fmt.Println("restored; the previous database is hub.db.before-restore")
	return nil
}
