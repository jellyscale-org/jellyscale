package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
	"jellyscale/internal/safelog"
)

// The operator's account commands write Postgres only: they call no running
// server, need no secret but the database password, and sign nobody in.

// accountChange is a command that changes one account, and what it says after.
type accountChange struct {
	apply func(context.Context, *pgxpool.Pool, string) (int64, error)
	done  string
}

var accountChanges = map[string]accountChange{
	"off": {apply: people.TurnOff, done: "is off"},
	"on":  {apply: people.TurnOn, done: "is on"},
}

func runAccount(args []string) {
	var cfg config.Config
	defer func() {
		if recovered := recover(); recovered != nil {
			location := contract.CrashLocation()
			cause := safelog.PanicCause(recovered)
			frames := safelog.CrashFrames()
			if cfg.Logs.Detailed {
				slog.Error("the account command crashed", "location", location, "crash", cause, "stack", frames, "detail", panicDetail(recovered))
			}
			printStartCrash("Not done", location, cause, frames)
			os.Exit(1)
		}
	}()
	clearPostgresEnv()

	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	change, changes := accountChanges[verb]
	if !changes && verb != "list" && verb != "devices" && verb != "sign-out" {
		fmt.Println("Not done: name what to do with accounts: list, devices, off, on or sign-out.")
		os.Exit(1)
	}
	var err error
	cfg, err = config.Read(configFlag(args))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	accountID := ""
	if index := slices.Index(args, "--account"); index >= 0 && index+1 < len(args) {
		accountID = args[index+1]
	}
	if verb != "list" && accountID == "" {
		fmt.Println("Not done: name the account with --account.")
		os.Exit(1)
	}
	deviceIndex := slices.Index(args, "--device")
	everyDevice := slices.Contains(args, "--all")
	if verb == "sign-out" && deviceIndex >= 0 && everyDevice {
		fmt.Println("Not done: give --device or --all, not both.")
		os.Exit(1)
	}
	if verb == "sign-out" && deviceIndex < 0 && !everyDevice {
		fmt.Println("Not done: name a device with --device, or every device with --all.")
		os.Exit(1)
	}
	password, err := config.Password()
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	configureLogs(cfg, password)
	pool, err := db.Open(context.Background(), databaseSettings(cfg, password))
	if err != nil {
		logStartDetail(cfg, "could not open the database", db.Underlying(err))
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	switch verb {
	case "list":
		listAccounts(cfg, pool, cfg.Identity)
		return
	case "devices":
		listAccountDevices(cfg, pool, accountID)
		return
	case "sign-out":
		deviceID := ""
		if deviceIndex >= 0 && deviceIndex+1 < len(args) {
			deviceID = args[deviceIndex+1]
		}
		signOutAccount(cfg, pool, accountID, deviceID, everyDevice)
		return
	}
	ended, err := change.apply(context.Background(), pool, accountID)
	if err != nil {
		accountError(cfg, err)
	}
	fmt.Printf("Account %s %s. Devices ended: %d.\n", accountID, change.done, ended)
}

func listAccountDevices(cfg config.Config, pool *pgxpool.Pool, accountID string) {
	devices, err := people.AccountDevices(context.Background(), pool, accountID)
	if err != nil {
		accountError(cfg, err)
	}
	fmt.Println("id\tapp\tname\tsignedInAt\tlastUsedAt")
	for _, device := range devices {
		name := ""
		if device.Name != nil {
			name = *device.Name
		}
		columns := []string{
			device.ID, device.App, name,
			device.SignedInAt.UTC().Format(time.RFC3339Nano), device.LastUsedAt.UTC().Format(time.RFC3339Nano),
		}
		for index, value := range columns {
			columns[index] = people.Printable(value)
		}
		fmt.Println(strings.Join(columns, "\t"))
	}
}

func signOutAccount(cfg config.Config, pool *pgxpool.Pool, accountID, deviceID string, everyDevice bool) {
	if everyDevice {
		ended, err := people.SignOutAll(context.Background(), pool, accountID)
		if err != nil {
			accountError(cfg, err)
		}
		fmt.Printf("Account %s: %d devices signed out.\n", accountID, ended)
		return
	}
	if err := people.SignOutOne(context.Background(), pool, accountID, deviceID); err != nil {
		accountError(cfg, err)
	}
	fmt.Printf("Device %s is signed out.\n", deviceID)
}

func accountError(cfg config.Config, err error) {
	if errors.Is(err, people.ErrNoAccount) {
		fmt.Println("Not done: no account has that id.")
		os.Exit(1)
	}
	if errors.Is(err, people.DeviceNotFound) {
		fmt.Println("Not done: no device of that account has that id.")
		os.Exit(1)
	}
	notDone(cfg, err)
}

func listAccounts(cfg config.Config, pool *pgxpool.Pool, identity config.Identity) {
	accounts, err := people.Accounts(context.Background(), pool, identity)
	if err != nil {
		notDone(cfg, err)
	}
	fmt.Println("id\tissuer\tsubject\tname\temail\tstate\tisOperator\tdevices\tcheck")
	for _, account := range accounts {
		columns := []string{
			account.ID, account.Issuer, account.Subject, account.Name, account.Email, account.State,
			strconv.FormatBool(account.IsOperator), strconv.Itoa(account.Devices), account.Check,
		}
		for index, value := range columns {
			columns[index] = people.Printable(value)
		}
		fmt.Println(strings.Join(columns, "\t"))
	}
}

func notDone(cfg config.Config, err error) {
	logStartDetail(cfg, "account command failed", err)
	fmt.Printf("Not done: %s.\n", db.Cause(err, contract.Location()))
	os.Exit(1)
}
