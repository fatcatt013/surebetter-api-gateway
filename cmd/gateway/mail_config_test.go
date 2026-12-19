package main

import (
	"testing"

	"github.com/surebetter/api-gateway/internal/accounts"
)

func TestMailerFrom_Off(t *testing.T) {
	m := mailerFrom(Config{EmailProvider: "off"})
	if _, ok := m.(accounts.OffMailer); !ok || m.Name() != "off" {
		t.Fatalf("off: %#v", m)
	}
}

func TestMailerFrom(t *testing.T) {
	if _, ok := mailerFrom(Config{}).(accounts.LogMailer); !ok {
		t.Fatal("the default is not the log provider")
	}
	full := Config{EmailProvider: "brevo", BrevoAPIKey: "k", EmailFrom: "noreply@x.example", EmailFromName: "SureBetter",
		AppPublicURL: "https://x.example"}
	if b, ok := mailerFrom(full).(*accounts.BrevoMailer); !ok || b.APIKey != "k" || b.FromEmail != "noreply@x.example" || b.FromName != "SureBetter" {
		t.Fatalf("brevo: %#v", mailerFrom(full))
	}
	for name, drop := range map[string]func(*Config){
		"key":  func(c *Config) { c.BrevoAPIKey = "" },
		"from": func(c *Config) { c.EmailFrom = "" },
		"url":  func(c *Config) { c.AppPublicURL = "" },
	} {
		c := full
		drop(&c)
		if _, ok := mailerFrom(c).(accounts.LogMailer); !ok {
			t.Errorf("brevo without %s did not fall back to log", name)
		}
	}
}
