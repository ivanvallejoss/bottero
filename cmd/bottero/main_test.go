package main

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ivanvallejoss/bottero/internal/config"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// check logs one line per route, with where each text comes from and the
// reply_delay, and no phone numbers or group JIDs.
func TestCheckDescribesTheRoutes(t *testing.T) {
	path := writeConfig(t, `{
		"defaults": {"keywords": {"ping": "pong"}, "default_reply": "No entendí.", "delay_notice": "Perdón la demora."},
		"routes": {
			"personal": {"people": ["5493624000001"], "rules": {"delay_notice": ""}},
			"familia": {"groups": ["120363000000000001@g.us"], "rules": {"keywords": {"cena": "A las 21."}, "image_ack": "Foto {size}", "reply_delay": "8s"}}
		}
	}`)
	var out bytes.Buffer
	if err := checkCmd(slog.New(slog.NewTextHandler(&out, nil)), []string{"-config", path}); err != nil {
		t.Fatalf("check: %v", err)
	}
	log := out.String()
	for _, want := range []string{
		`msg="configuration loaded" component=bottero routes=2`,
		`msg="route loaded" component=bottero route=familia people=0 groups=1 keywords=2 own_keywords=1 default_reply=inherited image_ack=own document_ack=off delay_notice=inherited reply_delay=own reply_delay_value=8s`,
		`msg="route loaded" component=bottero route=personal people=1 groups=0 keywords=1 own_keywords=0 default_reply=inherited image_ack=off document_ack=off delay_notice=off reply_delay=off reply_delay_value=0s`,
		`msg="configuration is valid"`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("no line with %q in:\n%s", want, log)
		}
	}
	for _, private := range []string{"5493624000001", "120363000000000001"} {
		if strings.Contains(log, private) {
			t.Errorf("the log shows %s:\n%s", private, log)
		}
	}
}

// check logs one line per destination, with its name and kind, and the
// connector with its address; no numbers or group JIDs here either.
func TestCheckDescribesTheDestinationsAndTheConnector(t *testing.T) {
	path := writeConfig(t, `{
		"destinations": {"ivan": "5493624000001", "familia": "120363000000000001@g.us"},
		"connector": {"listen": "127.0.0.1:8095"}
	}`)
	var out bytes.Buffer
	if err := checkCmd(slog.New(slog.NewTextHandler(&out, nil)), []string{"-config", path}); err != nil {
		t.Fatalf("check: %v", err)
	}
	log := out.String()
	for _, want := range []string{
		`msg="configuration loaded" component=bottero routes=0 destinations=2`,
		`msg="destination loaded" component=bottero destination=familia kind=group`,
		`msg="destination loaded" component=bottero destination=ivan kind=person`,
		`msg="connector loaded" component=bottero state=on listen=127.0.0.1:8095`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("no line with %q in:\n%s", want, log)
		}
	}
	for _, private := range []string{"5493624000001", "120363000000000001"} {
		if strings.Contains(log, private) {
			t.Errorf("the log shows %s:\n%s", private, log)
		}
	}
}

// Without its section, check says the connector is off: after turning it
// off, the journal shows it.
func TestCheckSaysTheConnectorIsOff(t *testing.T) {
	path := writeConfig(t, `{"destinations": {"ivan": "5493624000001"}}`)
	var out bytes.Buffer
	if err := checkCmd(slog.New(slog.NewTextHandler(&out, nil)), []string{"-config", path}); err != nil {
		t.Fatalf("check: %v", err)
	}
	if want := `msg="connector loaded" component=bottero state=off`; !strings.Contains(out.String(), want) {
		t.Errorf("no line with %q in:\n%s", want, out.String())
	}
}

// An invalid configuration makes check fail the same way run does, so main
// exits with exitConfig.
func TestCheckRejectsAnInvalidConfiguration(t *testing.T) {
	path := writeConfig(t, `{"routes": {"personal": {"people": ["5493624000001"], "rules": {"delay_notice": null}}}}`)
	var out bytes.Buffer
	err := checkCmd(slog.New(slog.NewTextHandler(&out, nil)), []string{"-config", path})
	if !errors.Is(err, config.ErrInvalid) {
		t.Fatalf("check error = %v, want ErrInvalid", err)
	}
	if strings.Contains(out.String(), "configuration is valid") {
		t.Errorf("check said the configuration is valid:\n%s", out.String())
	}
}
