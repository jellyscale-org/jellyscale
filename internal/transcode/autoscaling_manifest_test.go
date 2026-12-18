package transcode

import (
	"os"
	"strings"
	"testing"
)

const autoscalingDir = "../../deploy/kustomize/components/autoscaling/"

// manifestFields flattens each YAML document of a component file into
// "path=value" lines, such as "spec.triggers[].metadata.sslmode=verify-full".
// The files are plain block YAML; a folded or literal scalar's body is skipped.
// The repository has no YAML library, and these few keys need none.
func manifestFields(t *testing.T, file string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(autoscalingDir + file)
	if err != nil {
		t.Fatalf("read the autoscaling component: %v", err)
	}
	var docs [][]string
	type level struct {
		indent int
		path   string
	}
	var fields []string
	var stack []level
	skipDeeperThan := -1
	for _, line := range append(strings.Split(string(raw), "\n"), "---") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "---" {
			if len(fields) > 0 {
				docs = append(docs, fields)
			}
			fields, stack, skipDeeperThan = nil, nil, -1
			continue
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || (skipDeeperThan >= 0 && indent > skipDeeperThan) {
			continue
		}
		skipDeeperThan = -1
		listItem := strings.HasPrefix(trimmed, "- ")
		if listItem {
			trimmed = strings.TrimPrefix(trimmed, "- ")
		}
		for len(stack) > 0 && stack[len(stack)-1].indent >= indent {
			stack = stack[:len(stack)-1]
		}
		parent := ""
		if len(stack) > 0 {
			parent = stack[len(stack)-1].path
		}
		if listItem {
			parent += "[]"
			stack = append(stack, level{indent, parent})
			indent += 2
		}
		key, value, _ := strings.Cut(trimmed, ":")
		path := strings.TrimPrefix(parent+"."+key, ".")
		value = strings.Trim(strings.TrimSpace(value), `"`)
		switch value {
		case "":
			stack = append(stack, level{indent, path})
		case ">-", ">", "|", "|-":
			skipDeeperThan = indent
		default:
			fields = append(fields, path+"="+value)
		}
	}
	return docs
}

// manifestDocument returns the fields of the one document of the given kind.
func manifestDocument(t *testing.T, file, kind string) []string {
	t.Helper()
	var found [][]string
	for _, fields := range manifestFields(t, file) {
		for _, field := range fields {
			if field == "kind="+kind {
				found = append(found, fields)
			}
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s holds %d %s documents, want 1", file, len(found), kind)
	}
	return found[0]
}

// fieldsUnder lists the fields under a path prefix, and manifestValue the one value at a path.
func fieldsUnder(fields []string, prefix string) []string {
	var under []string
	for _, field := range fields {
		if strings.HasPrefix(field, prefix) {
			under = append(under, field)
		}
	}
	return under
}

func manifestValue(t *testing.T, fields []string, path string) string {
	t.Helper()
	under := fieldsUnder(fields, path+"=")
	if len(under) != 1 {
		t.Fatalf("%s is set %d times (%v), want once", path, len(under), under)
	}
	return strings.TrimPrefix(under[0], path+"=")
}

// scalerRole is the Postgres role the component's DatabaseRole makes.
func scalerRole(t *testing.T) string {
	t.Helper()
	return manifestValue(t, manifestDocument(t, "databaserole.yaml", "DatabaseRole"), "spec.name")
}

// KEDA logs in as the role the component makes, with the password CloudNativePG
// generated for it, and checks the database's certificate. A trigger that falls
// back to the owner's secret or user, takes a connection string, or weakens TLS
// fails here.
func TestTheScalerLogsInAsItsOwnRoleOverVerifiedTLS(t *testing.T) {
	role := manifestDocument(t, "databaserole.yaml", "DatabaseRole")
	auth := manifestDocument(t, "scaledobject.yaml", "TriggerAuthentication")
	scaled := manifestDocument(t, "scaledobject.yaml", "ScaledObject")

	if got := manifestValue(t, role, "spec.login"); got != "true" {
		t.Errorf("the DatabaseRole's login is %s, want true", got)
	}
	if got := manifestValue(t, role, "spec.password.mode"); got != "generate" {
		t.Errorf("the DatabaseRole's password mode is %s, want generate", got)
	}
	// CloudNativePG names the generated secret <DatabaseRole name>-password
	// unless password.secret names another.
	if got := fieldsUnder(role, "spec.password.secret"); len(got) != 0 {
		t.Errorf("the DatabaseRole names its own password secret: %v", got)
	}
	secret := manifestValue(t, role, "metadata.name") + "-password"
	if secret != "jellyscale-scaler-password" {
		t.Errorf("the generated secret is %s, want jellyscale-scaler-password", secret)
	}
	if user := manifestValue(t, role, "spec.name"); user != "jellyscale_scaler" {
		t.Errorf("the DatabaseRole makes %s, want jellyscale_scaler", user)
	}

	wantAuth := []string{
		"spec.secretTargetRef[].parameter=password",
		"spec.secretTargetRef[].name=" + secret,
		"spec.secretTargetRef[].key=password",
	}
	if got := fieldsUnder(auth, "spec."); strings.Join(got, "\n") != strings.Join(wantAuth, "\n") {
		t.Errorf("the TriggerAuthentication reads\n%s\nwant only\n%s", strings.Join(got, "\n"), strings.Join(wantAuth, "\n"))
	}

	if got := len(fieldsUnder(scaled, "spec.triggers[].type=")); got != 1 {
		t.Fatalf("the ScaledObject has %d triggers, want 1", got)
	}
	if got, want := manifestValue(t, scaled, "spec.triggers[].authenticationRef.name"), manifestValue(t, auth, "metadata.name"); got != want {
		t.Errorf("the trigger authenticates with %s, want the component's %s", got, want)
	}
	if got, want := manifestValue(t, scaled, "spec.triggers[].metadata.userName"), manifestValue(t, role, "spec.name"); got != want {
		t.Errorf("the trigger logs in as %s, want the DatabaseRole's %s", got, want)
	}
	if got := manifestValue(t, scaled, "spec.triggers[].metadata.sslmode"); got != "verify-full" {
		t.Errorf("the trigger's sslmode is %s, want verify-full", got)
	}
	// Each of these would replace the role, its password or its TLS settings.
	for _, field := range fieldsUnder(scaled, "spec.triggers[].") {
		for _, other := range []string{"connection", "password", "FromEnv"} {
			if strings.Contains(field, other) {
				t.Errorf("the trigger sets %s", field)
			}
		}
	}
}

// With minReplicaCount above zero KEDA leaves active scaling to the HPA and
// warns on apply that spec.pollingInterval is ignored.
func TestScaledObjectOmitsIgnoredPollingInterval(t *testing.T) {
	scaled := manifestDocument(t, "scaledobject.yaml", "ScaledObject")
	minReplicas := manifestValue(t, scaled, "spec.minReplicaCount")
	if minReplicas == "0" {
		return
	}
	if got := fieldsUnder(scaled, "spec.pollingInterval="); len(got) != 0 {
		t.Errorf("ScaledObject sets %v alongside minReplicaCount=%s; KEDA ignores pollingInterval when scale-to-zero is off", got, minReplicas)
	}
}
