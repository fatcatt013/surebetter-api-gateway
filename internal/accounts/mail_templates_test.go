package accounts

import (
	"strings"
	"testing"
)

func TestPaymentMailTemplates(t *testing.T) {
	cases := map[string]map[string]string{
		MailPaymentReceived:     {"plan": "Live", "amount": "1 990 Kč", "invoice_no": "20260001", "invoice_url": "https://x/app/account/billing"},
		MailPaymentFailed:       {"plan": "Live", "amount": "1 990 Kč", "pay_url": "https://form.fapi.cz/order-status-page/abc"},
		MailTrialEnds:           {"plan": "Pro", "ends_on": "26. 12. 2026", "price": "3 990 Kč"},
		MailPlanEnds:            {"plan": "Pro", "ends_on": "12. 1. 2027"},
		MailWithdrawalConfirmed: {"refund": "1 990 Kč", "refund_by": "1. 1. 2027"},
		MailPaymentLink:         {"plan": "Live", "amount": "1 990 Kč", "pay_url": "https://form.fapi.cz/order-status-page/abc"},
	}
	for kind, d := range cases {
		subject, text, _, err := renderMail(kind, d)
		if err != nil || subject == "" || !strings.Contains(text, "SureBetter") {
			t.Fatalf("%s: %q %q %v", kind, subject, text, err)
		}
		for k := range d {
			missing := map[string]string{}
			for k2, v := range d {
				if k2 != k {
					missing[k2] = v
				}
			}
			if _, _, _, err := renderMail(kind, missing); err == nil {
				t.Fatalf("%s without %s rendered", kind, k)
			}
		}
	}
}
