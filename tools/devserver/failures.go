package main

import (
	"context"
	"fmt"
	"net/http"
)

// What a developer does to make sign-in fail, to see what their app is told.

// stopProvider has the identity provider stop answering. It keeps its people.
func stopProvider(ctx context.Context, set options) error {
	if _, err := run(ctx, "docker", "stop", providerContainer(set)); err != nil {
		return fmt.Errorf("is the server running, with the same -provider-port? %w", err)
	}
	fmt.Println("The identity provider no longer answers.")
	return nil
}

func restartProvider(ctx context.Context, set options) error {
	if _, err := run(ctx, "docker", "start", providerContainer(set)); err != nil {
		return fmt.Errorf("is the server running, with the same -provider-port? %w", err)
	}
	if err := awaitProvider(ctx, providerAddress(set)); err != nil {
		return err
	}
	fmt.Println("The identity provider answers again.")
	return nil
}

// shutOut disables a person at the provider and makes the server's next check
// of their sign-ins due, which it would otherwise be only within the hour.
func shutOut(ctx context.Context, set options, person string) error {
	id, err := setDisabled(ctx, set, person, true)
	if err != nil {
		return err
	}
	// The server has no way to be asked, so this writes its disposable database.
	// The id is the provider's own, never what was typed.
	due := fmt.Sprintf("UPDATE provider_grants SET check_at = now() FROM accounts WHERE accounts.id = provider_grants.account_id AND accounts.subject = '%s'", id)
	if _, err := run(ctx, "docker", "exec", postgresContainer(set), "psql", "-U", "postgres", "-v", "ON_ERROR_STOP=1", "-c", due); err != nil {
		return fmt.Errorf("%s is shut out, but the server's check could not be made due (the same -port?): %w", person, err)
	}
	fmt.Printf("%s is shut out at the provider. The server notices within about a minute and signs their devices out.\n", person)
	return nil
}

func letIn(ctx context.Context, set options, person string) error {
	if _, err := setDisabled(ctx, set, person, false); err != nil {
		return err
	}
	fmt.Printf("%s may sign in at the provider again.\n", person)
	return nil
}

// setDisabled disables or enables a person at the provider and returns their id.
func setDisabled(ctx context.Context, set options, person string, disabled bool) (string, error) {
	id, err := personID(ctx, set, person)
	if err != nil {
		return "", err
	}
	fields := personFields(person)
	fields["disabled"] = disabled
	return id, call(ctx, http.MethodPut, providerAddress(set)+"/api/users/"+id, fields, nil)
}
