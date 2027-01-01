package main

import (
	"crypto/subtle"
	"errors"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
)

const (
	maxTrackedKeys    = 1000
	maxUsernameLength = 64
	// bcrypt ignores everything after 72 bytes, so longer passwords are refused.
	maxPasswordBytes = 72
	passwordHashCost = 12
)

// Authenticator checks logins against the single account from the environment.
type Authenticator struct {
	username     string
	passwordHash []byte
}

// NewAuthenticator validates the configured account. It fails if the username is
// empty or the hash is not a bcrypt hash.
func NewAuthenticator(username string, passwordHash string) (*Authenticator, error) {
	if username == "" || passwordHash == "" {
		return nil, errors.New("ADMIN_USERNAME and ADMIN_PASSWORD_HASH must be set")
	}
	if _, err := bcrypt.Cost([]byte(passwordHash)); err != nil {
		return nil, errors.New("ADMIN_PASSWORD_HASH is not a bcrypt hash: create one with \"falcon-ssm hash-password\" and keep the single quotes around it in .env")
	}
	return &Authenticator{username: username, passwordHash: []byte(passwordHash)}, nil
}

// Authenticate reports whether the credentials match the configured account.
func (authenticator *Authenticator) Authenticate(username string, password string) bool {
	if username == "" || password == "" || utf8.RuneCountInString(username) > maxUsernameLength || len(password) > maxPasswordBytes {
		return false
	}
	// Always check the hash so timing does not reveal whether the username matched.
	passwordMatches := bcrypt.CompareHashAndPassword(authenticator.passwordHash, []byte(password)) == nil
	usernameMatches := subtle.ConstantTimeCompare([]byte(username), []byte(authenticator.username)) == 1
	return passwordMatches && usernameMatches
}

// hashPassword returns a bcrypt hash for ADMIN_PASSWORD_HASH.
func hashPassword(password string) (string, error) {
	if password == "" {
		return "", errors.New("password must not be empty")
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), passwordHashCost)
	return string(hash), err
}

type throttleKey struct {
	username      string
	clientAddress string
}

// LoginThrottle tracks recent failed logins in memory by username and client
// address. Long-term IP banning is left to fail2ban.
type LoginThrottle struct {
	maxAttempts int
	lockout     time.Duration
	now         func() time.Time
	lock        sync.Mutex
	failures    map[throttleKey][]time.Time
}

// NewLoginThrottle locks a key after maxAttempts failures within lockout.
func NewLoginThrottle(maxAttempts int, lockout time.Duration) *LoginThrottle {
	return &LoginThrottle{
		maxAttempts: maxAttempts,
		lockout:     lockout,
		now:         time.Now,
		failures:    map[throttleKey][]time.Time{},
	}
}

func newThrottleKey(username string, clientAddress string) throttleKey {
	return throttleKey{strings.ToLower(username), clientAddress}
}

// IsLocked reports whether the username and client have used up their attempts.
func (throttle *LoginThrottle) IsLocked(username string, clientAddress string) bool {
	throttle.lock.Lock()
	defer throttle.lock.Unlock()
	key := newThrottleKey(username, clientAddress)
	windowStart := throttle.now().Add(-throttle.lockout)
	var recent []time.Time
	for _, failedAt := range throttle.failures[key] {
		if failedAt.After(windowStart) {
			recent = append(recent, failedAt)
		}
	}
	if len(recent) == 0 {
		delete(throttle.failures, key)
		return false
	}
	throttle.failures[key] = recent
	return len(recent) >= throttle.maxAttempts
}

// RecordFailure records a failed login. When the tracker is full, the key with
// the oldest latest failure is dropped.
func (throttle *LoginThrottle) RecordFailure(username string, clientAddress string) {
	throttle.lock.Lock()
	defer throttle.lock.Unlock()
	key := newThrottleKey(username, clientAddress)
	if _, tracked := throttle.failures[key]; !tracked && len(throttle.failures) >= maxTrackedKeys {
		throttle.dropOldest()
	}
	throttle.failures[key] = append(throttle.failures[key], throttle.now())
}

func (throttle *LoginThrottle) dropOldest() {
	var oldestKey throttleKey
	var oldestTime time.Time
	for key, failedAt := range throttle.failures {
		latest := failedAt[len(failedAt)-1]
		if oldestTime.IsZero() || latest.Before(oldestTime) {
			oldestKey, oldestTime = key, latest
		}
	}
	delete(throttle.failures, oldestKey)
}

// Reset clears failures after a successful login.
func (throttle *LoginThrottle) Reset(username string, clientAddress string) {
	throttle.lock.Lock()
	defer throttle.lock.Unlock()
	delete(throttle.failures, newThrottleKey(username, clientAddress))
}
