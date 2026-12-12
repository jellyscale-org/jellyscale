package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// revoker ends the pilot device's sign-in through the operator's account
// commands, not through the deployment's API: the same path an operator takes
// from the deployment's own machine.
type revoker interface {
	signOut(ctx context.Context, deviceID string) error
}

// commandRevoker runs an operator's account command, given as a command prefix
// whose remaining words the runner appends. What the command writes is kept for
// the leak scan only: none of it goes into a result.
type commandRevoker struct {
	prefix   string
	captured *[]string
}

func (rev *commandRevoker) run(ctx context.Context, words ...string) (string, error) {
	command := rev.prefix
	for _, word := range words {
		command += " " + shellWord(word)
	}
	out, err := exec.CommandContext(ctx, "sh", "-c", command).CombinedOutput()
	if rev.captured != nil {
		*rev.captured = append(*rev.captured, string(out))
	}
	if err == nil {
		return string(out), nil
	}
	var ended *exec.ExitError
	if errors.As(err, &ended) {
		return "", fmt.Errorf("the operator's account command exited %d", ended.ExitCode())
	}
	return "", fmt.Errorf("the operator's account command could not be run")
}

// accountForDevice finds the account holding deviceID from the account command's
// own list and device list. An account ID is never guessed from a film or a
// person's name, and a device the command cannot see is not signed out.
func (rev *commandRevoker) accountForDevice(ctx context.Context, deviceID string) (string, error) {
	out, err := rev.run(ctx, "list")
	if err != nil {
		return "", err
	}
	var accounts []string
	for index, line := range strings.Split(out, "\n") {
		if index == 0 {
			continue // the column headings
		}
		fields := strings.Split(line, "\t")
		if len(fields) > 0 && strings.TrimSpace(fields[0]) != "" {
			accounts = append(accounts, strings.TrimSpace(fields[0]))
		}
	}
	for _, account := range accounts {
		devices, err := rev.run(ctx, "devices", "--account", account)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(devices, "\n") {
			fields := strings.Split(line, "\t")
			if len(fields) > 0 && strings.TrimSpace(fields[0]) == deviceID {
				return account, nil
			}
		}
	}
	return "", fmt.Errorf("the operator's account command found no account holding the pilot's device")
}

func (rev *commandRevoker) signOut(ctx context.Context, deviceID string) error {
	account, err := rev.accountForDevice(ctx, deviceID)
	if err != nil {
		return err
	}
	_, err = rev.run(ctx, "sign-out", "--account", account, "--device", deviceID)
	return err
}

// shellWord keeps an operator's command and every word the runner appends to
// it whole, whatever spaces or quotes either holds.
func shellWord(word string) string {
	return "'" + strings.ReplaceAll(word, "'", "'\\''") + "'"
}
