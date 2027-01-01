package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTurnstileVerify(test *testing.T) {
	valid := `{"success":true,"action":"login","hostname":"manage.example.net"}`
	cases := []struct {
		name       string
		token      string
		statusCode int
		reply      string
		want       bool
	}{
		{"valid", "token", 200, valid, true},
		{"no token", "", 200, valid, false},
		{"long token", strings.Repeat("t", maxTurnstileTokenLength+1), 200, valid, false},
		{"rejected", "token", 200, `{"success":false,"error-codes":["timeout-or-duplicate"]}`, false},
		{"wrong action", "token", 200, `{"success":true,"action":"other","hostname":"manage.example.net"}`, false},
		{"wrong hostname", "token", 200, `{"success":true,"action":"login","hostname":"example.org"}`, false},
		{"success is not a boolean", "token", 200, `{"success":"true","action":"login","hostname":"manage.example.net"}`, false},
		{"not JSON", "token", 200, `<html>`, false},
		{"server error", "token", 500, valid, false},
	}
	for _, testCase := range cases {
		test.Run(testCase.name, func(test *testing.T) {
			cloudflare := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.PostFormValue("secret") != "secret" || request.PostFormValue("response") != "token" || request.PostFormValue("remoteip") != "192.0.2.1" {
					test.Error("unexpected form fields")
				}
				writer.WriteHeader(testCase.statusCode)
				io.WriteString(writer, testCase.reply)
			}))
			defer cloudflare.Close()
			verifier := NewTurnstileVerifier("secret", []string{"manage.example.net"})
			verifier.verifyURL = cloudflare.URL
			if got := verifier.Verify(testCase.token, "192.0.2.1"); got != testCase.want {
				test.Errorf("got %v, want %v", got, testCase.want)
			}
		})
	}
	verifier := NewTurnstileVerifier("secret", []string{"manage.example.net"})
	verifier.verifyURL = "http://127.0.0.1:1"
	if verifier.Verify("token", "192.0.2.1") {
		test.Error("unreachable server must reject")
	}
}
