package config

import (
	"encoding/base64"
	"errors"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"unicode"
)

// Identity is the operator's identity provider, as the file sets it. Its two
// secrets are not from the file.
type Identity struct {
	Issuer        string
	ClientID      string
	GroupsScope   string
	GroupsClaim   string
	NameClaim     string
	OperatorGroup string
	Operators     []string // Subjects who are operators whatever the provider says.
}

const loopbackOnly = "; http:// only for localhost, 127.0.0.1 or ::1"

func identityKeys() []key {
	const plain = "a plain name with no spaces"
	return []key{
		{name: "publicAddress", required: true, rule: "an https:// address with no path, query or fragment" + loopbackOnly + ", because over plain HTTP a sign-in crosses the network readable and passkeys don't work", valid: validPublicAddress},
		{name: "identity.issuer", required: true, rule: "an https:// address with no query or fragment" + loopbackOnly, valid: validAddress},
		{name: "identity.clientId", required: true, rule: plain, valid: validPlain},
		{name: "identity.groupsScope", rule: plain, valid: validPlain},
		{name: "identity.groupsClaim", rule: plain, valid: validPlain},
		{name: "identity.nameClaim", rule: plain + ", but not email, because jellyscale never publishes an email address", valid: validNameClaim},
		{name: "identity.operatorGroup", rule: plain, valid: validPlain},
		{name: "identity.operators", rule: "subjects separated by commas, none empty, with no spaces", valid: validSubjects},
	}
}

// identityProblems is what no single line can say. seen has each setting's line.
func identityProblems(seen map[string]int) []string {
	_, operatorsByGroup := seen["identity.operatorGroup"]
	_, operatorsBySubject := seen["identity.operators"]
	if operatorsByGroup || operatorsBySubject {
		return nil
	}
	return []string{"Not started: set identity.operatorGroup or identity.operators; without one no one can be an operator."}
}

func identityFrom(values map[string]string) Identity {
	identity := Identity{
		Issuer:        values["identity.issuer"],
		ClientID:      values["identity.clientId"],
		GroupsScope:   values["identity.groupsScope"],
		GroupsClaim:   values["identity.groupsClaim"],
		NameClaim:     values["identity.nameClaim"],
		OperatorGroup: values["identity.operatorGroup"],
	}
	if identity.GroupsScope == "" {
		identity.GroupsScope = "groups"
	}
	if identity.GroupsClaim == "" {
		identity.GroupsClaim = "groups"
	}
	if identity.NameClaim == "" {
		identity.NameClaim = "name"
	}
	if values["identity.operators"] != "" {
		identity.Operators = strings.Split(values["identity.operators"], ",")
	}
	return identity
}

// validAddress keeps what a person types and the server's secret off plain
// HTTP, except on the machine itself.
func validAddress(value string) bool {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || strings.ContainsAny(value, "?#") {
		return false
	}
	if parsed.Scheme == "https" {
		return true
	}
	host := parsed.Hostname()
	loopback := host == "localhost" || net.ParseIP(host).Equal(net.IPv4(127, 0, 0, 1)) || net.ParseIP(host).Equal(net.IPv6loopback)
	return parsed.Scheme == "http" && loopback
}

func validPublicAddress(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && parsed.Path == "" && validAddress(value)
}

func validPlain(value string) bool {
	return value != "" && !strings.ContainsFunc(value, unicode.IsSpace)
}

// validNameClaim refuses email, in any case, so that no line of the file makes the
// account's email address the name that apps are given.
func validNameClaim(value string) bool {
	return validPlain(value) && !strings.EqualFold(value, "email")
}

func validSubjects(value string) bool {
	return !slices.ContainsFunc(strings.Split(value, ","), func(subject string) bool { return !validPlain(subject) })
}

// IdentitySecrets are the provider client secret and the 32-byte key that seals
// what the server keeps from the provider, taken only from the environment.
func IdentitySecrets() (clientSecret string, sealKey []byte, err error) {
	var problems []error
	clientSecret = os.Getenv("JELLYSCALE_IDENTITY_CLIENT_SECRET")
	if clientSecret == "" {
		problems = append(problems, errors.New("Not started: environment variable JELLYSCALE_IDENTITY_CLIENT_SECRET is not set."))
	}
	encoded := os.Getenv("JELLYSCALE_IDENTITY_SEAL_KEY")
	if encoded == "" {
		problems = append(problems, errors.New("Not started: environment variable JELLYSCALE_IDENTITY_SEAL_KEY is not set."))
		return clientSecret, nil, errors.Join(problems...)
	}
	sealKey, decodeErr := base64.RawURLEncoding.DecodeString(encoded)
	if decodeErr != nil || len(sealKey) != 32 {
		problems = append(problems, errors.New("Not started: environment variable JELLYSCALE_IDENTITY_SEAL_KEY must be 32 random bytes as 43 base64url characters."))
	}
	return clientSecret, sealKey, errors.Join(problems...)
}
