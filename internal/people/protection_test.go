package people

import (
	"strings"
	"testing"
	"time"
)

func TestValidatePin(t *testing.T) {
	for _, valid := range []string{"0000", "1234", "123456", "98765432"} {
		if !ValidatePin(valid) {
			t.Errorf("ValidatePin(%q) = false, want true", valid)
		}
	}
	for _, invalid := range []string{"", "123", "123456789", "12ab", "12 34", " 1234", "1234\n", "١٢٣٤"} {
		if ValidatePin(invalid) {
			t.Errorf("ValidatePin(%q) = true, want false", invalid)
		}
	}
}

func TestHashPinAndVerifyPinHash(t *testing.T) {
	first, err := HashPin("4829")
	if err != nil {
		t.Fatalf("HashPin: %v", err)
	}
	second, err := HashPin("4829")
	if err != nil {
		t.Fatalf("HashPin second: %v", err)
	}
	if !strings.HasPrefix(first, "$argon2id$v=19$") {
		t.Fatalf("hash format = %q, want argon2id PHC string", first)
	}
	if first == second {
		t.Fatal("two hashes of the same PIN matched; salt must be random per PIN")
	}
	if strings.Contains(first, "4829") {
		t.Fatal("encoded hash leaked plaintext PIN")
	}
	if !VerifyPinHash("4829", first) {
		t.Fatal("VerifyPinHash rejected matching PIN")
	}
	if VerifyPinHash("4820", first) {
		t.Fatal("VerifyPinHash accepted wrong PIN")
	}
	for _, malformed := range []string{
		"",
		"4829",
		"$sha256$v=1$m=1,t=1,p=1$aa$bb",
		"$argon2id$v=18$m=19456,t=2,p=1$aa$bb",
		"$argon2id$v=19$m=99999999,t=2,p=1$aa$bb",
		"$argon2id$v=19$m=19456,t=2,p=1$!!!$!!!",
	} {
		if VerifyPinHash("4829", malformed) {
			t.Errorf("VerifyPinHash accepted malformed hash %q", malformed)
		}
	}
	if _, err := HashPin("12"); err != PinNotValid {
		t.Fatalf("HashPin short = %v, want PinNotValid", err)
	}
}

func TestPinLockoutDelayIsBounded(t *testing.T) {
	want := []struct {
		attempts int
		delay    time.Duration
	}{
		{0, 0},
		{1, 0},
		{2, 0},
		{3, 0},
		{4, 15 * time.Second},
		{5, 30 * time.Second},
		{6, 60 * time.Second},
		{7, 120 * time.Second},
		{8, 240 * time.Second},
		{9, MaxPinLockout},
		{10, MaxPinLockout},
		{500, MaxPinLockout},
	}
	for _, tc := range want {
		if got := pinLockoutDelay(tc.attempts); got != tc.delay {
			t.Errorf("pinLockoutDelay(%d) = %v, want %v", tc.attempts, got, tc.delay)
		}
	}
}

func TestShouldRecordActivityShortCircuitsInMemory(t *testing.T) {
	stale := time.Now().Add(-2 * time.Minute)
	fresh := time.Now().Add(-10 * time.Second)
	for _, tc := range []struct {
		name   string
		viewer Viewer
		want   bool
	}{
		{"non-shared device", Viewer{Shared: false, PinEnabled: true, LastActiveAt: stale}, false},
		{"no PIN enabled", Viewer{Shared: true, PinEnabled: false, LastActiveAt: stale}, false},
		{"limited profile", Viewer{Shared: true, PinEnabled: true, Limited: true, LastActiveAt: stale}, false},
		{"pin required", Viewer{Shared: true, PinEnabled: true, PinRequired: true, LastActiveAt: stale}, false},
		{"recently active shared device", Viewer{Shared: true, PinEnabled: true, LastActiveAt: fresh}, false},
		{"stale shared protected device", Viewer{Shared: true, PinEnabled: true, LastActiveAt: stale}, true},
	} {
		if got := ShouldRecordActivity(tc.viewer); got != tc.want {
			t.Errorf("%s: ShouldRecordActivity = %v, want %v", tc.name, got, tc.want)
		}
	}
}
