// Command devserver runs a disposable jellyscale for people building a client:
// the server built from this checkout, Postgres, PocketID with ready-made
// people, and invented films and shows. docs/client-development.md says how.
// It is a program of its own: nothing in it is part of the server.
package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/base64"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type options struct {
	port         int
	providerPort int
	web          string // The address browsers and apps use; empty for the server's own.
}

func (set options) publicAddress() string {
	if set.web != "" {
		return strings.TrimSuffix(set.web, "/")
	}
	return fmt.Sprintf("http://localhost:%d", set.port)
}

func main() {
	var set options
	flag.IntVar(&set.port, "port", 8420, "the server's port")
	flag.IntVar(&set.providerPort, "provider-port", 1411, "the identity provider's port")
	flag.StringVar(&set.web, "web", "", "the address of your web app's development server, which forwards /api to the server")
	flag.Parse()

	// A reader that has gone, such as tee at Ctrl-C, must not end the program
	// before it has removed what it started: writes then just fail.
	signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	var err error
	switch flag.Arg(0) {
	case "":
		err = serve(ctx, set)
	case "code":
		err = printLoginCode(ctx, set, flag.Arg(1))
	case "stop-provider":
		err = stopProvider(ctx, set)
	case "start-provider":
		err = restartProvider(ctx, set)
	case "shut-out":
		err = shutOut(ctx, set, flag.Arg(1))
	case "let-in":
		err = letIn(ctx, set, flag.Arg(1))
	default:
		err = fmt.Errorf("unknown command %q: give none to start the server, or code <person>, shut-out <person>, let-in <person>, stop-provider or start-provider", flag.Arg(0))
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, err)
		stop()
		os.Exit(1)
	}
}

// serve starts everything, waits for Ctrl-C or for a part to end, and removes it all.
func serve(ctx context.Context, set options) error {
	if err := checkTools(ctx); err != nil {
		return err
	}
	// Taken before anything is made, so a port in use is said at once and leaves nothing.
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", set.port))
	if err != nil {
		return err
	}
	defer listener.Close()
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	work, err := os.MkdirTemp(cache, "jellyscale-dev-")
	if err != nil {
		return err
	}
	// Deferred calls run last first, so this speaks after every removal.
	removed := true
	defer func() {
		if removed {
			fmt.Println("Stopped. Everything it started is removed.")
		}
	}()
	defer func() { removed = report(work, os.RemoveAll(work)) && removed }()

	fmt.Println("Building the server from this checkout.")
	binary := filepath.Join(work, "jellyscale")
	if _, err := run(ctx, "go", "build", "-o", binary, "./cmd/jellyscale"); err != nil {
		return fmt.Errorf("run this from the top of a jellyscale checkout: %w", err)
	}
	fmt.Println("Making the films and shows.")
	films := filepath.Join(work, "films")
	if err := makeCollection(ctx, films); err != nil {
		return err
	}

	fmt.Println("Starting Postgres and the identity provider.")
	database, err := startPostgres(ctx, set)
	defer func() { removed = database.remove() && removed }()
	if err != nil {
		return err
	}
	identity, err := startProvider(ctx, set)
	defer func() { removed = identity.remove() && removed }()
	if err != nil {
		return err
	}

	config := filepath.Join(work, "jellyscale.conf")
	if err := writeConfig(config, work, set, database, identity); err != nil {
		return err
	}
	env := append(os.Environ(),
		"JELLYSCALE_DATABASE_PASSWORD="+database.password,
		"JELLYSCALE_IDENTITY_CLIENT_SECRET="+identity.clientSecret,
		"JELLYSCALE_IDENTITY_SEAL_KEY="+secret(),
	)
	roles, cancel := context.WithCancel(ctx)
	names := []string{"api", "worker", "stream"}
	ended := make(chan error, len(names))
	running := 0
	defer func() {
		cancel()
		for range running {
			<-ended
		}
	}()
	ready := map[string]<-chan string{}
	for _, role := range names {
		listening, err := startRole(roles, binary, role, config, env, ended)
		if err != nil {
			return err
		}
		ready[role] = listening
		running++
	}
	addresses := map[string]string{}
	for _, role := range names {
		select {
		case addresses[role] = <-ready[role]:
		case err := <-ended:
			running--
			return err
		case <-ctx.Done():
			return nil
		}
	}
	front := serveFront(listener, addresses["api"], addresses["stream"])
	defer front.Close()
	printReady(set, films)
	select {
	case err := <-ended:
		running--
		return err
	case <-ctx.Done():
		return nil
	}
}

func checkTools(ctx context.Context) error {
	if _, err := run(ctx, "docker", "info"); err != nil {
		return fmt.Errorf("this needs Docker, running: %w", err)
	}
	encoders, err := run(ctx, "ffmpeg", "-hide_banner", "-encoders")
	if err != nil {
		return fmt.Errorf("this needs ffmpeg and ffprobe: %w", err)
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		return fmt.Errorf("this needs ffprobe: %w", err)
	}
	for _, encoder := range []string{"libx264", "libx265", "libsvtav1"} {
		if !strings.Contains(encoders, " "+encoder+" ") {
			return fmt.Errorf("this needs ffmpeg built with %s", encoder)
		}
	}
	return nil
}

func writeConfig(path, work string, set options, database postgres, identity provider) error {
	made := filepath.Join(work, "made")
	if err := os.Mkdir(made, 0o755); err != nil {
		return err
	}
	lines := []string{
		"listen = 127.0.0.1:0", // Each role takes a free port; the front sends requests to it.
		"publicAddress = " + set.publicAddress(),
		"database.host = 127.0.0.1",
		"database.port = " + database.port,
		"database.name = postgres",
		"database.user = postgres",
		"database.tls = disable",
		"identity.issuer = " + identity.address,
		"identity.clientId = " + identity.clientID,
		"identity.operatorGroup = " + operatorsGroup,
		"location.films.kind = disk",
		"location.films.path = " + filepath.Join(work, "films"),
		"location.made.kind = disk",
		"location.made.path = " + made,
		"made.location = made",
	}
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// startRole runs one role of the server and shows what it writes. When the role
// says it is ready, the returned channel gives the address it said it listens
// on, empty for one that listens on none. ended is told when it exits.
func startRole(ctx context.Context, binary, role, config string, env []string, ended chan<- error) (<-chan string, error) {
	command := exec.CommandContext(ctx, binary, role, "--config", config)
	command.Env = env
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 10 * time.Second
	reader, writer := io.Pipe()
	command.Stdout, command.Stderr = writer, writer
	if err := command.Start(); err != nil {
		return nil, err
	}
	ready := make(chan string, 1)
	go func() {
		address := ""
		lines := bufio.NewScanner(reader)
		for lines.Scan() {
			fmt.Printf("%-6s | %s\n", role, lines.Text())
			if listening, found := strings.CutPrefix(lines.Text(), "Listening on "); found {
				address = strings.TrimSuffix(listening, ".")
			}
			if strings.HasPrefix(lines.Text(), "Ready: ") {
				ready <- address
			}
		}
		_, _ = io.Copy(io.Discard, reader) // A line too long to show must not block the role.
	}()
	go func() {
		err := command.Wait()
		_ = writer.Close()
		ended <- fmt.Errorf("the %s role ended (%v); its lines are above", role, err)
	}()
	return ready, nil
}

func printReady(set options, films string) {
	flags := ""
	if set.port != 8420 {
		flags = fmt.Sprintf(" -port %d", set.port)
	}
	if set.providerPort != 1411 {
		flags += fmt.Sprintf(" -provider-port %d", set.providerPort)
	}
	fmt.Printf(`
jellyscale is ready.
  Server's address:   %s
  Server listens on:  http://127.0.0.1:%d
  Identity provider:  http://localhost:%d
  People:             operator, viewer, outsider (not let in)
  Login code:         go run ./tools/devserver%s code viewer
  Sign-in failures:   shut-out viewer, let-in viewer, stop-provider, start-provider
  Films and shows:    %s
Press Ctrl-C to stop and remove everything.

`, set.publicAddress(), set.port, set.providerPort, flags, films)
}

// report says what could not be removed, and whether it was.
func report(what string, err error) bool {
	if err != nil {
		fmt.Printf("Could not remove %s: %v\n", what, err)
	}
	return err == nil
}

// run runs a command to its end and returns what it wrote.
func run(ctx context.Context, name string, args ...string) (string, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	if err != nil {
		return string(out), fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, out)
	}
	return string(out), nil
}

func secret() string {
	random := make([]byte, 32)
	_, _ = rand.Read(random) // Never fails: crypto/rand ends the program instead.
	return base64.RawURLEncoding.EncodeToString(random)
}
