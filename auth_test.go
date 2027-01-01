package main

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func TestAuthenticator(test *testing.T) {
	longest := strings.Repeat("p", maxPasswordBytes)
	hash, err := bcrypt.GenerateFromPassword([]byte(longest), bcrypt.MinCost)
	if err != nil {
		test.Fatal(err)
	}
	authenticator, err := NewAuthenticator("admin", string(hash))
	if err != nil {
		test.Fatal(err)
	}
	cases := []struct {
		username string
		password string
		want     bool
	}{
		{"admin", longest, true},
		{"admin", longest + "x", false},
		{"admin", "wrong", false},
		{"Admin", longest, false},
		{"", longest, false},
		{"admin", "", false},
	}
	for _, testCase := range cases {
		if got := authenticator.Authenticate(testCase.username, testCase.password); got != testCase.want {
			test.Errorf("%q with %d byte password: got %v", testCase.username, len(testCase.password), got)
		}
	}
}

func TestAuthenticatorRejectsBadConfiguration(test *testing.T) {
	for _, account := range [][2]string{{"", "$2a$12$x"}, {"admin", ""}, {"admin", "scrypt:32768:8:1$salt$hash"}} {
		if _, err := NewAuthenticator(account[0], account[1]); err == nil {
			test.Errorf("accepted %v", account)
		}
	}
}

func TestLoginThrottle(test *testing.T) {
	now := time.Now()
	throttle := NewLoginThrottle(2, time.Minute)
	throttle.now = func() time.Time { return now }
	throttle.RecordFailure("admin", "192.0.2.1")
	if throttle.IsLocked("admin", "192.0.2.1") {
		test.Error("locked too early")
	}
	throttle.RecordFailure("ADMIN", "192.0.2.1")
	if !throttle.IsLocked("admin", "192.0.2.1") || throttle.IsLocked("admin", "192.0.2.2") {
		test.Error("lock must apply to this username and address only")
	}
	now = now.Add(time.Minute)
	if throttle.IsLocked("admin", "192.0.2.1") {
		test.Error("lock did not expire")
	}
	for index := range maxTrackedKeys + 10 {
		throttle.RecordFailure(fmt.Sprint("user", index), "192.0.2.1")
	}
	if len(throttle.failures) != maxTrackedKeys {
		test.Errorf("tracking %d keys, want %d", len(throttle.failures), maxTrackedKeys)
	}
}
