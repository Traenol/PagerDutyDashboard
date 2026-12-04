package main

// Why a responder fails Notification Readiness, worded from the contact methods
// and high-urgency notification rules they actually have. Slack is not
// supported, so it is never mentioned.

import "strings"

var mobileKinds = []struct{ typ, label string }{
	{"phone_contact_method", "phone"},
	{"sms_contact_method", "SMS"},
	{"push_notification_contact_method", "push"},
}

// joinWords renders "a", "a and b" or "a, b and c".
func joinWords(w []string, and string) string {
	if len(w) < 2 {
		return strings.Join(w, "")
	}
	return strings.Join(w[:len(w)-1], ", ") + " " + and + " " + w[len(w)-1]
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// notReadyReason is only meaningful for a user with no high-urgency rule that
// uses an enabled phone, SMS or push contact method.
func notReadyReason(u User) string {
	const email = "email_contact_method"
	usable, disabled := map[string]bool{}, map[string]bool{}
	for _, m := range u.CMs {
		if m.Enabled != nil && !*m.Enabled {
			disabled[m.Type] = true
		} else {
			usable[m.Type] = true
		}
	}
	ruled := map[string]bool{} // contact method types used by high-urgency rules
	for _, r := range u.Rules {
		if r.Urgency == "high" {
			ruled[r.ContactMethod.Type] = true
		}
	}

	var set, off, offRuled []string
	for _, k := range mobileKinds {
		switch {
		case usable[k.typ]:
			set = append(set, k.label)
		case disabled[k.typ]:
			off = append(off, k.label)
		}
		// any rule on a mobile method that did not qualify points at a disabled one
		if ruled[k.typ] {
			offRuled = append(offRuled, k.label)
		}
	}
	current := "They have no high-urgency notification rules at all."
	if ruled[email] {
		current = "Their high-urgency rules only use email."
	} else if len(ruled) > 0 {
		current = "They have no high-urgency rule using a supported contact method."
	}
	var disabledRule string
	if len(offRuled) > 0 {
		disabledRule = "A high-urgency rule uses " + joinWords(offRuled, "and") + ", but that contact method is disabled."
	}

	switch {
	case len(set) > 0:
		first := capitalize(joinWords(set, "and")) + " set up, but no high-urgency notification rule uses " + pick(len(set) > 1, "them", "it") + "."
		return first + " " + pick(disabledRule != "", disabledRule, current) + " Add a high-urgency rule using " + joinWords(set, "or") + "."
	case disabledRule != "":
		return disabledRule + " Re-enable it, or add a different phone, SMS or push method with a high-urgency rule."
	case len(off) > 0:
		return capitalize(joinWords(off, "and")) + " set up but disabled, and no high-urgency rule uses " + pick(len(off) > 1, "them", "it") + ". " + current + " Re-enable it (or add another phone, SMS or push method), then add a high-urgency rule."
	}
	only := "No supported contact methods"
	if usable[email] || disabled[email] {
		only = "Only email set up"
	}
	return only + ": no phone, SMS or push contact method. Add one, then a high-urgency notification rule that uses it."
}

func pick(c bool, a, b string) string {
	if c {
		return a
	}
	return b
}
