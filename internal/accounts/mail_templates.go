package accounts

import (
	"fmt"
	"html"
	"regexp"
	"strings"
)

// Mail kinds (email_log.kind), one Czech template each; the comment lists the data keys a template reads. Phase 4 adds
// the payment mails the same way (a constant, a template, a test case): payment_received {plan, amount, invoice_no,
// invoice_url}, payment_failed {plan, amount, pay_url}, trial_ends {plan, ends_on, price}, plan_ends {plan, ends_on},
// withdrawal_confirmed {refund, refund_by}. email_log.kind has no CHECK, so a new kind needs no migration.
const (
	MailSignupCode      = "signup_code"       // code, minutes
	MailEmailChangeCode = "email_change_code" // code, minutes
	MailResetLink       = "reset_link"        // link, minutes
	MailTest            = "test"              // nothing
)

const mailSignature = "\n\nTým SureBetter"

// mailTemplates renders a kind's subject and plain text from its data. A subject never carries a code or a link (the
// subject stays in email_log after the body is cleared).
var mailTemplates = map[string]func(d map[string]string) (subject, text string){
	MailSignupCode: func(d map[string]string) (string, string) {
		return "SureBetter: ověřovací kód", fmt.Sprintf("Dobrý den,\n\nváš ověřovací kód pro SureBetter je:\n\n%s\n\n"+
			"Kód platí %s minut. Pokud jste si účet nezakládali, tento e-mail můžete ignorovat.", d["code"], d["minutes"]) + mailSignature
	},
	MailEmailChangeCode: func(d map[string]string) (string, string) {
		return "SureBetter: potvrzení nového e-mailu", fmt.Sprintf("Dobrý den,\n\npro potvrzení této adresy u účtu SureBetter zadejte kód:\n\n%s\n\n"+
			"Kód platí %s minut. Pokud jste o změnu e-mailu nežádali, tento e-mail můžete ignorovat.", d["code"], d["minutes"]) + mailSignature
	},
	MailResetLink: func(d map[string]string) (string, string) {
		return "SureBetter: obnovení hesla", fmt.Sprintf("Dobrý den,\n\nNové heslo k účtu SureBetter si nastavíte na tomto odkazu:\n\n%s\n\n"+
			"Odkaz platí %s minut a lze ho použít jen jednou. Pokud jste o obnovení hesla nežádali, tento e-mail můžete ignorovat.",
			d["link"], d["minutes"]) + mailSignature
	},
	MailTest: func(map[string]string) (string, string) {
		return "SureBetter: testovací e-mail", "Dobrý den,\n\ntoto je testovací e-mail z nastavení SureBetter. Odesílání funguje." + mailSignature
	},
}

// mailRequired lists the data keys each kind reads; renderMail refuses a kind whose data lacks one (or has it empty),
// so queueMail fails inside the caller's transaction instead of queueing a mail with a hole in it.
var mailRequired = map[string][]string{
	MailSignupCode:      {"code", "minutes"},
	MailEmailChangeCode: {"code", "minutes"},
	MailResetLink:       {"link", "minutes"},
	MailTest:            nil,
}

var codeParagraph = regexp.MustCompile(`^[0-9]{6}$`)

// renderMail renders kind with d into a subject, the plain text and a minimal HTML copy of the same text (Brevo needs
// htmlContent): paragraphs, a link paragraph clickable, a code paragraph large. An unknown kind is an error.
func renderMail(kind string, d map[string]string) (subject, text, htmlBody string, err error) {
	tpl, ok := mailTemplates[kind]
	if !ok {
		return "", "", "", fmt.Errorf("unknown mail kind %q", kind)
	}
	for _, k := range mailRequired[kind] {
		if d[k] == "" {
			return "", "", "", fmt.Errorf("mail kind %q: missing data %q", kind, k)
		}
	}
	subject, text = tpl(d)
	var b strings.Builder
	b.WriteString(`<!DOCTYPE html><html lang="cs"><body style="font-family:Arial,Helvetica,sans-serif;font-size:15px;line-height:1.5;color:#1a1a1a">`)
	for _, para := range strings.Split(text, "\n\n") {
		p := strings.TrimSpace(para)
		switch {
		case codeParagraph.MatchString(p):
			b.WriteString(`<p style="font-family:monospace;font-size:28px;font-weight:700;letter-spacing:6px">` + p + `</p>`)
		case strings.HasPrefix(p, "https://") || strings.HasPrefix(p, "http://"):
			u := html.EscapeString(p)
			b.WriteString(`<p><a href="` + u + `">` + u + `</a></p>`)
		default:
			b.WriteString("<p>" + strings.ReplaceAll(html.EscapeString(p), "\n", "<br>") + "</p>")
		}
	}
	b.WriteString("</body></html>")
	return subject, text, b.String(), nil
}
