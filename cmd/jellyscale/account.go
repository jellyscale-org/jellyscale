package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5/pgxpool"

	"jellyscale/internal/config"
	"jellyscale/internal/contract"
	"jellyscale/internal/db"
	"jellyscale/internal/people"
)

// The operator's account commands write Postgres only: they call no running
// server, need no secret but the database password, and sign nobody in.

// accountChange is a command that changes one account, and what it says after.
type accountChange struct {
	apply func(context.Context, *pgxpool.Pool, string) (int64, error)
	done  string
}

var accountChanges = map[string]accountChange{
	"off":      {apply: people.TurnOff, done: "is off"},
	"on":       {apply: people.TurnOn, done: "is on"},
	"sign-out": {apply: people.SignOutAll, done: "is signed out"},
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
	if !changes && verb != "list" {
		fmt.Println("Not done: name what to do with accounts: list, off, on or sign-out.")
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
	if changes && accountID == "" {
		fmt.Println("Not done: name the account with --account.")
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

	if !changes {
		listAccounts(pool, cfg.Identity)
		return
	}
	ended, err := change.apply(context.Background(), pool, accountID)
	if errors.Is(err, people.ErrNoAccount) {
		fmt.Println("Not done: no account has that id.")
		os.Exit(1)
	}
	if err != nil {
		notDone(err)
	}
	fmt.Printf("Account %s %s. Devices ended: %d.\n", accountID, change.done, ended)
}

func listAccounts(pool *pgxpool.Pool, identity config.Identity) {
	accounts, err := people.Accounts(context.Background(), pool, identity)
	if err != nil {
		notDone(err)
	}
	fmt.Println("id\tissuer\tsubject\tname\temail\tstate\tisOperator\tdevices\tcheck")
	for _, account := range accounts {
		columns := []string{
			account.ID, account.Issuer, account.Subject, account.Name, account.Email, account.State,
			strconv.FormatBool(account.IsOperator), strconv.Itoa(account.Devices), account.Check,
		}
		for index, value := range columns {
			columns[index] = printable(value)
		}
		fmt.Println(strings.Join(columns, "\t"))
	}
}

// printable keeps what the provider sent from breaking the list's columns or
// driving the operator's terminal.
func printable(value string) string {
	return strings.Map(func(letter rune) rune {
		if unicode.IsControl(letter) {
			return ' '
		}
		return letter
	}, value)
}

func notDone(err error) {
	fmt.Printf("Not done: %s.\n", db.Cause(err, contract.Location()))
	os.Exit(1)
}
