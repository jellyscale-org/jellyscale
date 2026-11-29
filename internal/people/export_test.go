package people

import (
	"encoding/base64"
	"encoding/json"
	"time"
)

// Expired is a sealed pending sign-in as it is once left at the provider too
// long. A check holding the deployment's seal key can't wait out the real time.
func (service *Service) Expired(sealed string) (string, error) {
	pending, err := service.OpenPending(sealed)
	if err != nil {
		return "", err
	}
	pending.Expires = time.Now().Add(-time.Second)
	plain, err := json.Marshal(pending)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(service.seal(plain, "pending sign-in")), nil
}
