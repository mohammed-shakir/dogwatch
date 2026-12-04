package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // the image has no zoneinfo; TZ sets the local day

	"dogwatch/hub/internal/app"
	"dogwatch/hub/internal/password"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

const usage = `usage: hub <command> [flags]

commands:
  serve             run the hub
  healthcheck       exit 0 if the local hub answers /healthz
  backup            back up the database now, next to a running hub
  restore <backup>  replace the database with a backup; the hub must be stopped
  user add <name>   add an account; the password is read from standard input
  user passwd <name>
                    set a new password from standard input and end the
                    account's sessions
  push init         create the push key, once
  boot-notice       tell the phones the Pi restarted; runs at boot, before unlock
  unlock-notice     tell the phones the container is unlocked`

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
	case "user":
		err = user(args)
	case "push":
		err = pushInit(args)
	case "boot-notice":
		err = bootNotice(args)
	case "unlock-notice":
		err = unlockNotice(args)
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

// The push key and the phones' push addresses, outside the encrypted container.
func pushFlag(fs *flag.FlagSet) *string {
	return fs.String("push", "/push", "push directory")
}

func serve(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", ":8080", "address to listen on")
	data := dataFlag(fs)
	pushDir := pushFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Without a usable push key the hub still serves, with notifications off.
	p := app.Push{Dir: *pushDir}
	if keys, err := push.LoadKeys(*pushDir); err != nil {
		slog.Warn("notifications are off", "err", err)
	} else {
		p.Sender = push.NewSender(keys, nil)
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
	return app.Serve(ctx, ln, st, p)
}

func pushInit(args []string) error {
	const use = "usage: hub push init [-push DIR] -subject https://APP_HOST:PORT"
	if len(args) == 0 || args[0] != "init" {
		return errors.New(use)
	}
	fs := flag.NewFlagSet("push init", flag.ContinueOnError)
	dir := pushFlag(fs)
	subject := fs.String("subject", "", "the app's address, sent to push services as the contact")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *subject == "" || fs.NArg() != 0 {
		return errors.New(use)
	}
	if _, err := push.Init(*dir, *subject); err != nil {
		return err
	}
	fmt.Println("created the push key")
	return nil
}

// bootNotice runs from dogwatch-boot-notice.service. It gives up on its own
// before the unit's limit, so it can report what it missed.
func bootNotice(args []string) error {
	fs := flag.NewFlagSet("boot-notice", flag.ContinueOnError)
	dir := pushFlag(fs)
	limit := fs.Duration("for", 19*time.Minute, "how long to keep trying")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, *limit)
	defer cancel()
	return app.BootNotice(ctx, *dir, func(k push.Keys) *push.Sender { return push.NewSender(k, nil) }, os.Stdout)
}

// unlockNotice runs from dogwatch-unlock, next to the serving hub.
func unlockNotice(args []string) error {
	fs := flag.NewFlagSet("unlock-notice", flag.ContinueOnError)
	data := dataFlag(fs)
	dir := pushFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	keys, err := push.LoadKeys(*dir)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	st, err := store.Open(ctx, *data)
	if err != nil {
		return err
	}
	defer st.Close()
	return app.UnlockNotice(ctx, st, push.NewSender(keys, nil), os.Stdout)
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

var validUsername = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,31}$`)

// user manages accounts. Passwords come from standard input, so they are
// typed at a hidden prompt and never appear in a command line.
func user(args []string) error {
	const use = "usage: hub user add [-data DIR] [-name DISPLAY_NAME] USERNAME < password\n" +
		"       hub user passwd [-data DIR] USERNAME < password"
	if len(args) > 0 {
		switch args[0] {
		case "add":
			return userAdd(args[1:], use)
		case "passwd":
			return userPasswd(args[1:], use)
		}
	}
	return errors.New(use)
}

func userAdd(args []string, use string) error {
	fs := flag.NewFlagSet("user add", flag.ContinueOnError)
	data := dataFlag(fs)
	name := fs.String("name", "", "display name (default: the username)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(use)
	}
	username := strings.ToLower(fs.Arg(0))
	if !validUsername.MatchString(username) {
		return errors.New("a username is 1 to 32 lowercase letters, digits, dots, dashes, or underscores")
	}
	display := strings.TrimSpace(*name)
	if display == "" {
		display = username
	}
	pw, err := readPassword()
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, *data)
	if err != nil {
		return err
	}
	defer st.Close()
	hash, took, err := hashPassword(pw)
	if err != nil {
		return err
	}
	if _, err := st.CreateUser(ctx, time.Now(), username, display, hash); err != nil {
		return err
	}
	fmt.Printf("added %s; hashing the password took %.2f s\n", username, took.Seconds())
	return nil
}

// userPasswd sets a new password and ends every session of the account, for
// a forgotten password or a lost phone.
func userPasswd(args []string, use string) error {
	fs := flag.NewFlagSet("user passwd", flag.ContinueOnError)
	data := dataFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New(use)
	}
	username := strings.ToLower(fs.Arg(0))
	pw, err := readPassword()
	if err != nil {
		return err
	}
	ctx := context.Background()
	st, err := store.Open(ctx, *data)
	if err != nil {
		return err
	}
	defer st.Close()
	u, _, err := st.UserByName(ctx, username)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("there is no account %q", username)
	}
	if err != nil {
		return err
	}
	hash, took, err := hashPassword(pw)
	if err != nil {
		return err
	}
	ended, err := st.SetPassword(ctx, time.Now(), u.ID, hash, 0, "password_reset")
	if err != nil {
		return err
	}
	fmt.Printf("changed the password of %s and ended %d sessions; hashing the password took %.2f s\n",
		username, ended, took.Seconds())
	return nil
}

func readPassword() (string, error) {
	pw, err := password.Read(os.Stdin)
	if err != nil {
		return "", err
	}
	return pw, password.Check(pw)
}

func hashPassword(pw string) (string, time.Duration, error) {
	start := time.Now()
	hash, err := password.Hash(pw, password.Default)
	return hash, time.Since(start), err
}
