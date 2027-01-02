package main

import (
	"strings"
	"testing"
)

func TestPasswordRefusesEmptyLine(t *testing.T) {
	t.Setenv("KALIUMSTORAGE_PASSWORD", "")
	if _, err := password(strings.NewReader("\n")); err == nil {
		t.Fatal("empty password accepted")
	}
	if pw, err := password(strings.NewReader("secret-pass\r\n")); err != nil || pw != "secret-pass" {
		t.Fatalf("got %q, %v", pw, err)
	}
}
