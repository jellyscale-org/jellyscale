package pocketid

import (
	"fmt"
	"net/http"
	"os/exec"
)

// LoginCode makes a one-time login code for a person, which a browser types or
// opens at /lc/<code> to sign in without a passkey. A code that lives longer
// than 15 minutes is the long form (12 characters), the only one the provider's
// code page takes when e-mailed codes are off, which is how the container runs.
func (provider *Provider) LoginCode(userID string) string {
	path := fmt.Sprintf("/api/users/%s/one-time-access-token", userID)
	return stringField(provider.t, decodeObject(provider.t, provider.api(http.MethodPost, path, map[string]any{"ttl": "1h"})), "token")
}

// Log is what the container has written, for a check that failed.
func (provider *Provider) Log() string {
	out, err := exec.Command("docker", "logs", provider.name).CombinedOutput()
	if err != nil {
		return fmt.Sprintf("no log of %s: %v\n%s", provider.name, err, out)
	}
	return string(out)
}
