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
	"text/tabwriter"
	"time"
	_ "time/tzdata" // the image has no zoneinfo; TZ sets the local day

	"dogwatch/hub/internal/app"
	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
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
  camera list|add|set
                    show or change the camera registry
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
	case "camera":
		err = camera(args)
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
	broker := fs.String("mqtt", "tcp://mosquitto:1883", "MQTT broker; empty turns recording Frigate's messages off")
	brokerUser := fs.String("mqtt-user", "hub", "MQTT username")
	brokerPassword := fs.String("mqtt-password-file", "/run/secrets/mqtt_hub_password", "file holding the MQTT password")
	frigateURL := fs.String("frigate", "http://frigate:5000", "Frigate's internal API; empty: not used")
	go2rtcURL := fs.String("go2rtc", "http://frigate:1984", "go2rtc's API inside Frigate, for live video; empty: nothing plays live")
	origin := fs.String("origin", os.Getenv("APP_ORIGIN"), "the app's address, https://APP_HOST:PORT, for the certificate check; empty: not checked")
	caddy := fs.String("caddy", "caddy:8443", "where the hub reaches Caddy")
	if err := fs.Parse(args); err != nil {
		return err
	}
	// Without a usable push key the hub still serves, with notifications off.
	cfg := app.Config{Push: app.Push{Dir: *pushDir}}
	if keys, err := push.LoadKeys(*pushDir); err != nil {
		slog.Warn("notifications are off", "err", err)
	} else {
		cfg.Push.Sender = push.NewSender(keys, nil)
	}
	// Likewise without the broker's password, with recording off.
	if *broker != "" {
		if pw, err := os.ReadFile(*brokerPassword); err != nil {
			slog.Warn("recording Frigate's messages is off", "err", err)
		} else {
			cfg.Broker = ingest.Broker{URL: *broker, User: *brokerUser, Password: strings.TrimSpace(string(pw))}
		}
	}
	if *frigateURL != "" {
		cfg.Frigate = frigate.NewClient(*frigateURL, nil)
	}
	if *go2rtcURL != "" {
		cfg.Go2rtc = frigate.NewLive(*go2rtcURL)
	}
	cfg.Site = app.Site{Origin: *origin, Caddy: *caddy}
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
	return app.Serve(ctx, ln, st, cfg)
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

// camera shows and changes the camera registry. Frigate's config defines the
// cameras; the registry adds how the app names and orders them.
func camera(args []string) error {
	const use = "usage: hub camera list [-data DIR]\n" +
		"       hub camera add [-data DIR] -room ROOM [-name NAME] [-stream STREAM] [-sort N] [-status STATUS] KEY\n" +
		"       hub camera set [-data DIR] [-room ROOM] [-name NAME] [-stream STREAM] [-sort N] [-status STATUS] KEY\n" +
		"KEY is the camera's name in Frigate's config. STATUS is planned, active, or retired; add makes it planned."
	if len(args) == 0 {
		return errors.New(use)
	}
	fs := flag.NewFlagSet("camera "+args[0], flag.ContinueOnError)
	data := dataFlag(fs)
	room := fs.String("room", "", "the room it watches")
	name := fs.String("name", "", "the name the app shows (default: the room)")
	stream := fs.String("stream", "", "go2rtc's name for its live stream (default: the key)")
	sort := fs.Int64("sort", 0, "position in the app (default: after the others)")
	status := fs.String("status", "planned", "planned, active, or retired")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	ctx := context.Background()
	open := func() (*store.Store, error) { return store.Open(ctx, *data) }
	switch {
	case args[0] == "list" && fs.NArg() == 0:
		st, err := open()
		if err != nil {
			return err
		}
		defer st.Close()
		return printCameras(ctx, st)
	case args[0] == "add" && fs.NArg() == 1:
		key := fs.Arg(0)
		if err := frigate.CheckCameraName(key); err != nil {
			return err
		}
		c := store.Camera{Key: key, Room: strings.TrimSpace(*room), Name: strings.TrimSpace(*name),
			Stream: *stream, Sort: *sort, Status: *status}
		if c.Room == "" {
			return errors.New("-room is required")
		}
		if c.Name == "" {
			c.Name = c.Room
		}
		if c.Stream == "" {
			c.Stream = key
		}
		if err := frigate.CheckStreamName(c.Stream); err != nil {
			return err
		}
		st, err := open()
		if err != nil {
			return err
		}
		defer st.Close()
		if _, err := st.AddCamera(ctx, time.Now(), c); err != nil {
			return err
		}
		return printCameras(ctx, st)
	case args[0] == "set" && fs.NArg() == 1:
		var ch store.CameraChange
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "room":
				ch.Room = room
			case "name":
				ch.Name = name
			case "stream":
				ch.Stream = stream
			case "sort":
				ch.Sort = sort
			case "status":
				ch.Status = status
			}
		})
		for _, v := range []*string{ch.Room, ch.Name, ch.Stream} {
			if v != nil && strings.TrimSpace(*v) == "" {
				return errors.New("a room, name, or stream can't be empty")
			}
		}
		if ch.Stream != nil {
			if err := frigate.CheckStreamName(*ch.Stream); err != nil {
				return err
			}
		}
		st, err := open()
		if err != nil {
			return err
		}
		defer st.Close()
		if _, err := st.UpdateCamera(ctx, time.Now(), fs.Arg(0), ch); errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("there is no camera %q", fs.Arg(0))
		} else if err != nil {
			return err
		}
		return printCameras(ctx, st)
	}
	return errors.New(use)
}

func printCameras(ctx context.Context, st *store.Store) error {
	cams, err := st.Cameras(ctx)
	if err != nil {
		return err
	}
	if len(cams) == 0 {
		fmt.Println("no cameras")
		return nil
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SORT\tKEY\tNAME\tROOM\tSTATUS\tSTREAM")
	for _, c := range cams {
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n", c.Sort, c.Key, c.Name, c.Room, c.Status, c.Stream)
	}
	return w.Flush()
}
