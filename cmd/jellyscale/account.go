package main

import (
	"context"
	"errors"
	"fmt"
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
	"jellyscale/internal/playback"
)

// The operator's account commands write Postgres only: they call no running
// server, need no secret but the database password, and sign nobody in.

// accountChange is a command that changes one account, and what it says after.
type accountChange struct {
	apply func(context.Context, *pgxpool.Pool, string) (int64, error)
	done  string
}

var accountChanges = map[string]accountChange{
	"off":       {apply: people.TurnOff, done: "is off"},
	"on":        {apply: people.TurnOn, done: "is on"},
	"approve":   {apply: people.ApproveAccount, done: "is approved"},
	"unapprove": {apply: people.UnapproveAccount, done: "is unapproved"},
}

func runAccount(args []string) {
	defer func() {
		if recovered := recover(); recovered != nil {
			fmt.Printf("Not done: a crash at %s. Report it with its location.\n", contract.CrashLocation())
			os.Exit(1)
		}
	}()
	clearPostgresEnv()

	verb := ""
	if len(args) > 0 {
		verb = args[0]
	}
	change, changes := accountChanges[verb]
	if !changes && verb != "list" && verb != "view" && verb != "devices" && verb != "sign-out" {
		fmt.Println("Not done: name what to do with accounts: list, view, devices, off, on, approve, unapprove or sign-out.")
		os.Exit(1)
	}
	cfg, err := config.Read(configFlag(args))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	accountID := ""
	if index := slices.Index(args, "--account"); index >= 0 && index+1 < len(args) {
		accountID = args[index+1]
	}
	if verb != "list" && verb != "view" && accountID == "" {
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
	pool, err := db.Open(context.Background(), databaseSettings(cfg, password))
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
	defer pool.Close()

	switch verb {
	case "list":
		listAccounts(pool, cfg.Identity)
		return
	case "view":
		listSignedIn(pool, cfg.Identity)
		return
	case "devices":
		listAccountDevices(pool, accountID)
		return
	case "sign-out":
		deviceID := ""
		if deviceIndex >= 0 && deviceIndex+1 < len(args) {
			deviceID = args[deviceIndex+1]
		}
		signOutAccount(pool, accountID, deviceID, everyDevice)
		return
	}
	ended, err := change.apply(context.Background(), pool, accountID)
	if err != nil {
		accountError(err)
	}
	if verb == "unapprove" {
		if err := playback.EndForAccount(context.Background(), pool, accountID, playback.AccessChanged); err != nil {
			notDone(err)
		}
	}
	fmt.Printf("Account %s %s. Devices ended: %d.\n", accountID, change.done, ended)
}

// listSignedIn prints the operator's view of everyone signed in: the accounts
// with a live device, every profile those accounts hold, and each live device.
// It names no watched history, preference, credential, network or location fact.
func listSignedIn(pool *pgxpool.Pool, identity config.Identity) {
	signedIn, err := people.SignedInAccounts(context.Background(), pool, identity)
	if err != nil {
		notDone(err)
	}
	fmt.Println("accounts:")
	fmt.Println("id\tissuer\tsubject\tname\temail\tstate\tapproved\tisOperator\tdevices\tcheck")
	for _, each := range signedIn {
		a := each.Account
		columns := []string{
			a.ID, a.Issuer, a.Subject, a.Name, a.Email, a.State,
			strconv.FormatBool(a.Approved), strconv.FormatBool(a.IsOperator), strconv.Itoa(a.Devices), a.Check,
		}
		printColumns(columns)
	}
	fmt.Println()
	fmt.Println("profiles:")
	fmt.Println("id\taccount\tname")
	for _, each := range signedIn {
		for _, profile := range each.Profiles {
			printColumns([]string{profile.ID, each.Account.ID, profile.Name})
		}
	}
	fmt.Println()
	fmt.Println("devices:")
	fmt.Println("id\taccount\tprofile\tapp\tname\tsignedInAt\tlastUsedAt")
	for _, each := range signedIn {
		for _, device := range each.Devices {
			name := ""
			if device.Name != nil {
				name = *device.Name
			}
			printColumns([]string{
				device.ID, each.Account.ID, device.ProfileID, device.App, name,
				device.SignedInAt.UTC().Format(time.RFC3339Nano), device.LastUsedAt.UTC().Format(time.RFC3339Nano),
			})
		}
	}
}

func printColumns(columns []string) {
	for index, value := range columns {
		columns[index] = people.Printable(value)
	}
	fmt.Println(strings.Join(columns, "\t"))
}

func listAccountDevices(pool *pgxpool.Pool, accountID string) {
	devices, err := people.AccountDevices(context.Background(), pool, accountID)
	if err != nil {
		accountError(err)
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

func signOutAccount(pool *pgxpool.Pool, accountID, deviceID string, everyDevice bool) {
	if everyDevice {
		ended, err := people.SignOutAll(context.Background(), pool, accountID)
		if err != nil {
			accountError(err)
		}
		fmt.Printf("Account %s: %d devices signed out.\n", accountID, ended)
		return
	}
	if err := people.SignOutOne(context.Background(), pool, accountID, deviceID); err != nil {
		accountError(err)
	}
	fmt.Printf("Device %s is signed out.\n", deviceID)
}

func accountError(err error) {
	if errors.Is(err, people.ErrNoAccount) {
		fmt.Println("Not done: no account has that id.")
		os.Exit(1)
	}
	if errors.Is(err, people.DeviceNotFound) {
		fmt.Println("Not done: no device of that account has that id.")
		os.Exit(1)
	}
	notDone(err)
}

func listAccounts(pool *pgxpool.Pool, identity config.Identity) {
	accounts, err := people.Accounts(context.Background(), pool, identity)
	if err != nil {
		notDone(err)
	}
	fmt.Println("id\tissuer\tsubject\tname\temail\tstate\tapproved\tisOperator\tdevices\tcheck")
	for _, account := range accounts {
		columns := []string{
			account.ID, account.Issuer, account.Subject, account.Name, account.Email, account.State,
			strconv.FormatBool(account.Approved), strconv.FormatBool(account.IsOperator), strconv.Itoa(account.Devices), account.Check,
		}
		for index, value := range columns {
			columns[index] = people.Printable(value)
		}
		fmt.Println(strings.Join(columns, "\t"))
	}
}

func notDone(err error) {
	fmt.Printf("Not done: %s.\n", db.Cause(err, contract.Location()))
	os.Exit(1)
}
