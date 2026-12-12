// Command devserver runs a disposable jellyscale for people building a client:
// the server built from this checkout, Postgres, PocketID with ready-made
// people, and invented films and shows.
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
	"math/big"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type options struct {
	port         int
	providerPort int
	web          string // The address browsers and apps use; empty for the server's own.
	workers      int
	workerCPU    string // Cores each worker may use, as a plain number; empty for no cap.
	workerMemory int    // Each worker's worker.memory in MiB, the reserve for its slotted jobs included.
	storage      string // Where the films are kept: disk, or s3.
	films        string // A folder of films to serve instead of the invented ones.
	rigSlow      bool   // Test rig: each worker on one CPU, told it has four.
}

func (set options) publicAddress() string {
	if set.web != "" {
		return strings.TrimSuffix(set.web, "/")
	}
	return fmt.Sprintf("http://localhost:%d", set.port)
}

func (set options) validate() error {
	if set.workers < 1 {
		return fmt.Errorf("-workers is %d, want at least 1", set.workers)
	}
	if set.workerMemory < 1 {
		return fmt.Errorf("-worker-memory is %d, want a positive number of MiB", set.workerMemory)
	}
	if set.storage != "disk" && set.storage != "s3" {
		return fmt.Errorf("-storage is %q, want disk or s3", set.storage)
	}
	if _, err := set.quota(); err != nil {
		return err
	}
	if set.rigSlow && set.workerCPU != "" {
		return fmt.Errorf("-rig-slow-worker sets the workers' CPUs itself: drop -worker-cpu")
	}
	return nil
}

// workerBackOff is how long a worker that ended waits to be started again.
const workerBackOff = 30 * time.Second

// rigMarker is the line devserver prints when -rig-slow-worker is on. The
// pilot reads it from the log and labels every result it makes then.
const rigMarker = "rig-slow-worker: on"

// coresShape is a plain decimal number of cores, as -worker-cpu takes it.
var coresShape = regexp.MustCompile(`^([0-9]+(\.[0-9]*)?|\.[0-9]+)([eE][-+]?[0-9]+)?$`)

// quota is the systemd CPUQuota for one worker: -worker-cpu cores as a
// percentage, or "" when uncapped. The cores are read as an exact decimal
// fraction, so 0.29 cores is CPUQuota=29%, never a float's rounding of it.
func (set options) quota() (string, error) {
	if set.workerCPU == "" {
		return "", nil
	}
	refuse := func() (string, error) {
		return "", fmt.Errorf("-worker-cpu is %q, want a positive number of cores such as 0.5, 1 or 2.72", set.workerCPU)
	}
	if !coresShape.MatchString(set.workerCPU) {
		return refuse()
	}
	cores, ok := new(big.Rat).SetString(set.workerCPU)
	if !ok || cores.Sign() <= 0 {
		return refuse()
	}
	percent := new(big.Rat).Mul(cores, big.NewRat(100, 1))
	return formatPercent(percent), nil
}

// formatPercent writes a percentage as the exact decimal it is: percent
// times a power of ten is a whole number, for every terminating decimal.
func formatPercent(percent *big.Rat) string {
	scaled := new(big.Rat).Set(percent)
	digits := 0
	for !scaled.IsInt() && digits < 30 {
		scaled.Mul(scaled, big.NewRat(10, 1))
		digits++
	}
	text := scaled.Num().String()
	if digits == 0 {
		return text + "%"
	}
	for len(text) <= digits {
		text = "0" + text
	}
	return text[:len(text)-digits] + "." + text[len(text)-digits:] + "%"
}

func main() {
	var set options
	flag.IntVar(&set.port, "port", 8420, "the server's port")
	flag.IntVar(&set.providerPort, "provider-port", 1411, "the identity provider's port")
	flag.StringVar(&set.web, "web", "", "the address of your web app's development server, which forwards /api to the server")
	flag.IntVar(&set.workers, "workers", 1, "how many worker processes to run")
	flag.StringVar(&set.workerCPU, "worker-cpu", "", "cores each worker may use, such as 0.5, 1 or 2.72; needs systemd-run --user (a systemd host), and is uncapped without it")
	flag.IntVar(&set.workerMemory, "worker-memory", 8192, "each worker's memory in MiB (worker.memory), 800 MiB of it kept for its slotted jobs; small, it saturates the transcode budget in a few streams")
	flag.StringVar(&set.storage, "storage", "disk", "where the films are kept: disk, or s3 (a disposable SeaweedFS store, as in test/s3-lib.sh)")
	flag.BoolVar(&set.rigSlow, "rig-slow-worker", false, "test rig, never evidence: pin each worker to one CPU while telling it it has four (GOMAXPROCS=4), so the server admits a re-encode the worker then makes near real time; the pilot's recovery gate needs this to see a stall on a fast host")
	flag.StringVar(&set.films, "films", "", "a folder of films to serve, read only, instead of the invented ones (the pilot's fixture matrix, say)")
	flag.Parse()
	if err := set.validate(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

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
	if err := checkWorkerCap(ctx, set); err != nil {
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
	if _, err := run(ctx, "go", "build", "-o", binary, "jellyscale/cmd/jellyscale"); err != nil {
		return fmt.Errorf("run this from the top of a jellyscale checkout: %w", err)
	}
	films := filepath.Join(work, "films")
	if set.films != "" {
		if films, err = filepath.Abs(set.films); err != nil {
			return err
		}
	} else {
		fmt.Println("Making the films and shows.")
		if err := makeCollection(ctx, films); err != nil {
			return err
		}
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

	var store *seaweed
	if set.storage == "s3" {
		fmt.Println("Starting the object store for the films.")
		started, err := startSeaweed(ctx, work, set)
		store = &started
		defer func() { removed = store.remove() && removed }()
		if err != nil {
			return err
		}
		fmt.Println("Putting the films in the object store.")
		if err := store.upload(ctx, films); err != nil {
			return err
		}
	}

	config := filepath.Join(work, "jellyscale.conf")
	if err := writeConfig(config, work, films, set, database, identity, store); err != nil {
		return err
	}
	// The operator's account commands against this disposable deployment, with
	// its config and database password already in place. The password stays in
	// this owner-only file and is never printed.
	account := filepath.Join(work, "account")
	if err := writeAccountCommand(account, binary, config, database.password); err != nil {
		return err
	}
	env := append(os.Environ(),
		"JELLYSCALE_DATABASE_PASSWORD="+database.password,
		"JELLYSCALE_IDENTITY_CLIENT_SECRET="+identity.clientSecret,
		"JELLYSCALE_IDENTITY_SEAL_KEY="+secret(),
	)
	if store != nil {
		env = append(env,
			"JELLYSCALE_LOCATION_FILMS_ACCESS_KEY_ID="+store.key,
			"JELLYSCALE_LOCATION_FILMS_SECRET_ACCESS_KEY="+store.secret,
		)
	}
	roles, cancel := context.WithCancel(ctx)
	type process struct {
		label string
		role  string
	}
	processes := []process{{label: "api", role: "api"}}
	for number := range set.workers {
		label := "worker"
		if set.workers > 1 {
			label = fmt.Sprintf("worker-%d", number+1)
		}
		processes = append(processes, process{label: label, role: "worker"})
	}
	processes = append(processes, process{label: "stream", role: "stream"})
	ended := make(chan processEnd, len(processes))
	running := 0
	defer func() {
		cancel()
		for range running {
			<-ended
		}
	}()
	ready := map[string]<-chan string{}
	for _, entry := range processes {
		listening, err := startRole(roles, binary, entry.label, entry.role, config, env, set, ended)
		if err != nil {
			return err
		}
		ready[entry.label] = listening
		running++
	}
	addresses := map[string]string{}
	dead := map[string]bool{}
	for _, entry := range processes {
		if dead[entry.label] {
			continue
		}
		started := false
		for !started && !dead[entry.label] {
			select {
			case addresses[entry.role] = <-ready[entry.label]:
				started = true
			case end := <-ended:
				running--
				dead[end.label] = true
				if end.role != "worker" {
					return end.err
				}
				fmt.Printf("A worker ended while the deployment was starting (%v); continuing without it.\n", end.err)
			case <-ctx.Done():
				return nil
			}
		}
	}
	front := serveFront(listener, addresses["api"], addresses["stream"])
	defer front.Close()
	if set.rigSlow {
		fmt.Println(rigMarker + " (each worker on one CPU, told it has four; results made against this server are not evidence)")
	}
	printReady(set, films, account)
	// A worker ending does not end the deployment: recovery trials kill
	// one on purpose, the rest keeps serving, and the dead one is replaced
	// — as a Deployment replaces its pod — so the next trial has a worker
	// to kill again. Any other role ending still stops everything, as
	// before.
	for {
		select {
		case end := <-ended:
			running--
			if end.role == "worker" {
				fmt.Printf("A worker ended (%v); starting it again in %v.\n", end.err, workerBackOff)
				// After a back-off, as a Deployment restarts a pod: a recovery
				// trial's takeover must come from the spare worker, not the
				// dead one's replacement.
				select {
				case <-time.After(workerBackOff):
				case <-ctx.Done():
					return nil
				}
				// Its ready signal is not needed again: the channel is
				// buffered, and the pid= line already named the process.
				if _, err := startRole(roles, binary, end.label, end.role, config, env, set, ended); err != nil {
					return err
				}
				running++
				continue
			}
			return end.err
		case <-ctx.Done():
			return nil
		}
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

// checkWorkerCap says whether a capped worker can run here: each one runs
// under systemd-run --user --scope with a CPUQuota, which needs a systemd
// user session. Uncapped workers need none of it.
func checkWorkerCap(ctx context.Context, set options) error {
	quota, err := set.quota()
	if err != nil {
		return err
	}
	if quota == "" {
		return nil
	}
	if _, err := exec.LookPath("systemd-run"); err != nil {
		return fmt.Errorf("-worker-cpu needs systemd-run --user, which is not on PATH: %w", err)
	}
	if _, err := run(ctx, "systemd-run", "--user", "--scope", "-p", "CPUQuota="+quota, "--", "true"); err != nil {
		return fmt.Errorf("-worker-cpu needs a systemd user session (systemd-run --user --scope): %w", err)
	}
	return nil
}

func writeConfig(path, work, filmsDir string, set options, database postgres, identity provider, films *seaweed) error {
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
	}
	if films == nil {
		lines = append(lines,
			"location.films.kind = disk",
			"location.films.path = "+filmsDir,
		)
	} else {
		lines = append(lines,
			"location.films.kind = s3",
			"location.films.endpoint = "+films.endpoint,
			"location.films.bucket = "+films.bucket,
			"location.films.region = "+films.region,
		)
	}
	lines = append(lines,
		"location.made.kind = disk",
		"location.made.path = "+made,
		"made.location = made",
		// A development machine's workers run with no container memory limit, so their budget is set.
		"worker.memory = "+strconv.Itoa(set.workerMemory),
	)
	return os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// startRole runs one process of the server and shows what it writes. When it
// says it is ready, the returned channel gives the address it said it listens
// on, empty for one that listens on none. ended is told when it exits. A
// worker with -worker-cpu runs under systemd-run --user --scope with that
// CPUQuota, so N workers cannot borrow each other's cores.
// processEnd is one started process leaving, told by its ending goroutine.
type processEnd struct {
	label string
	role  string
	err   error
}

func startRole(ctx context.Context, binary, label, role, config string, env []string, set options, ended chan<- processEnd) (<-chan string, error) {
	args := []string{binary, role, "--config", config}
	if role == "worker" {
		quota, err := set.quota()
		if err != nil {
			return nil, err
		}
		if quota != "" {
			args = append([]string{"systemd-run", "--user", "--scope", "-p", "CPUQuota=" + quota, "--"}, args...)
		}
	}
	command := exec.CommandContext(ctx, args[0], args[1:]...)
	command.Env = env
	if role == "worker" && set.rigSlow {
		// The rig misstates capacity on purpose: GOMAXPROCS says four CPUs,
		// the affinity gives one (worker-N on CPU N-1), and ffmpeg inherits it.
		cpu := 0
		if number, found := strings.CutPrefix(label, "worker-"); found {
			parsed, err := strconv.Atoi(number)
			if err != nil {
				return nil, fmt.Errorf("worker label %q has no number", label)
			}
			cpu = parsed - 1
		}
		command = exec.CommandContext(ctx, "taskset", append([]string{"-c", fmt.Sprint(cpu)}, args...)...)
		command.Env = append(env, "GOMAXPROCS=4")
	}
	command.Cancel = func() error { return command.Process.Signal(syscall.SIGTERM) }
	command.WaitDelay = 10 * time.Second
	reader, writer := io.Pipe()
	command.Stdout, command.Stderr = writer, writer
	if err := command.Start(); err != nil {
		return nil, err
	}
	// Named so a recovery trial can find this worker's process by its log
	// label, and with the kernel's start time of that pid, so a killer can
	// tell this process from a later one the kernel gave the same pid. With
	// -worker-cpu the pid is systemd-run's; the killer resolves the worker
	// inside its scope from there.
	rig := ""
	if role == "worker" && set.rigSlow {
		rig = " " + rigMarker // On every pid line a kill needs, so no rig run goes unlabelled.
	}
	fmt.Printf("%s pid=%d start=%s%s\n", label, command.Process.Pid, procStart(command.Process.Pid), rig)
	ready := make(chan string, 1)
	go func() {
		address := ""
		lines := bufio.NewScanner(reader)
		for lines.Scan() {
			fmt.Printf("%-9s | %s\n", label, lines.Text())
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
		ended <- processEnd{label: label, role: role, err: fmt.Errorf("the %s process ended (%v); its lines are above", label, err)}
	}()
	return ready, nil
}

// writeAccountCommand writes the command an operator runs to change accounts
// on this disposable server: it passes this deployment's config and the
// database password to jellyscale's own account command.
func writeAccountCommand(path, binary, config, password string) error {
	script := "#!/bin/sh\n" +
		"set -eu\n" +
		"export JELLYSCALE_DATABASE_PASSWORD=" + quoteWord(password) + "\n" +
		"exec " + quoteWord(binary) + " account \"$@\" --config " + quoteWord(config) + "\n"
	return os.WriteFile(path, []byte(script), 0o700)
}

// quoteWord keeps a word whole in the shell command, whatever it contains.
func quoteWord(word string) string {
	return "'" + strings.ReplaceAll(word, "'", "'\\''") + "'"
}

func printReady(set options, films, account string) {
	flags := ""
	if set.port != 8420 {
		flags = fmt.Sprintf(" -port %d", set.port)
	}
	if set.providerPort != 1411 {
		flags += fmt.Sprintf(" -provider-port %d", set.providerPort)
	}
	workers := fmt.Sprintf("%d worker(s)", set.workers)
	if quota, _ := set.quota(); quota != "" {
		workers += ", each capped at " + set.workerCPU + " core(s) (CPUQuota=" + quota + ")"
	}
	kept := "on disk in " + films
	if set.storage == "s3" {
		kept = "in a disposable SeaweedFS bucket (made from " + films + ")"
	}
	fmt.Printf(`
jellyscale is ready.
  Server's address:   %s
  Server listens on:  http://127.0.0.1:%d
  Identity provider:  http://localhost:%d
  Workers:            %s
  People:             operator, viewer, outsider (not let in)
  Login code:         go run ./tools/devserver%s code viewer
  Sign-in failures:   shut-out viewer, let-in viewer, stop-provider, start-provider
  Operator account:   %s (jellyscale account commands against this server)
  Films and shows:    kept %s
Press Ctrl-C to stop and remove everything.

`, set.publicAddress(), set.port, set.providerPort, workers, flags, account, kept)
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

// procStart is the kernel's start time of pid (field 22 of /proc/pid/stat, in
// clock ticks since boot), or "unknown" off Linux.
func procStart(pid int) string {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "unknown"
	}
	// comm may hold spaces and parentheses: the fields follow the last ")".
	text := string(stat)
	fields := strings.Fields(text[strings.LastIndex(text, ")")+1:])
	if len(fields) < 20 {
		return "unknown"
	}
	return fields[19]
}
