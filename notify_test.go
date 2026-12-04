package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestNotReadyReason(t *testing.T) {
	const email = `{"type":"email_contact_method","enabled":true}`
	const phone = `{"type":"phone_contact_method","enabled":true}`
	const push = `{"type":"push_notification_contact_method"}`
	const smsOff = `{"type":"sms_contact_method","enabled":false}`
	rule := func(cm string) string { return `{"urgency":"high","contact_method":` + cm + `}` }
	for _, c := range []struct{ methods, rules, want string }{
		{email, rule(email), "Only email set up: no phone, SMS or push contact method."},
		{"", "", "No supported contact methods: no phone"},
		{email + `,{"type":"slack_contact_method"}`, "", "Only email set up:"},
		{`{"type":"slack_contact_method"}`, "", "No supported contact methods:"},
		{email + "," + phone, rule(email), "Phone set up, but no high-urgency notification rule uses it. Their high-urgency rules only use email. Add a high-urgency rule using phone."},
		{phone + "," + push, "", "Phone and push set up, but no high-urgency notification rule uses them. They have no high-urgency notification rules at all. Add a high-urgency rule using phone or push."},
		{smsOff, rule(smsOff), "A high-urgency rule uses SMS, but that contact method is disabled."},
		{smsOff, "", "SMS set up but disabled, and no high-urgency rule uses it."},
		{smsOff + "," + push, rule(smsOff), "Push set up, but no high-urgency notification rule uses it. A high-urgency rule uses SMS, but that contact method is disabled. Add"},
	} {
		var u User
		if err := json.Unmarshal([]byte(`{"contact_methods":[`+c.methods+`],"notification_rules":[`+c.rules+`]}`), &u); err != nil {
			t.Fatal(err)
		}
		if got := notReadyReason(u); !strings.HasPrefix(got, c.want) {
			t.Errorf("methods %s\n got %q\nwant %q", c.methods, got, c.want)
		}
	}
}
