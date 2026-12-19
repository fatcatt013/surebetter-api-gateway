package main

import (
	"github.com/rs/zerolog/log"

	"github.com/surebetter/api-gateway/internal/accounts"
)

// mailerFrom picks the email provider: off when EMAIL_PROVIDER=off (nothing is sent or queued; sign-up needs no code), brevo when EMAIL_PROVIDER=brevo and BREVO_API_KEY, EMAIL_FROM and APP_PUBLIC_URL
// (the links in mails need the app's address) are all set; otherwise the log provider, with an error line when brevo
// was asked for and a warning for an unknown provider name.
func mailerFrom(cfg Config) accounts.Mailer {
	switch cfg.EmailProvider {
	case "", "log":
		return accounts.LogMailer{}
	case "off":
		return accounts.OffMailer{}
	case "brevo":
	default:
		log.Warn().Str("EMAIL_PROVIDER", cfg.EmailProvider).Msg("email: unknown provider, using the log provider")
		return accounts.LogMailer{}
	}
	var missing []string
	for name, v := range map[string]string{"BREVO_API_KEY": cfg.BrevoAPIKey, "EMAIL_FROM": cfg.EmailFrom, "APP_PUBLIC_URL": cfg.AppPublicURL} {
		if v == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		log.Error().Strs("missing", missing).Msg("email: EMAIL_PROVIDER=brevo but settings are missing; using the log provider")
		return accounts.LogMailer{}
	}
	return &accounts.BrevoMailer{APIKey: cfg.BrevoAPIKey, FromEmail: cfg.EmailFrom, FromName: cfg.EmailFromName}
}
