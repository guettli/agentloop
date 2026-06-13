// Package redact strips sensitive material from strings before they reach
// daemon logs or other operator-visible output.
//
// The configured repoURL of a loop may carry credentials in the user:token@host
// form (the git remote of at least one configured loop does), so any log or
// format site that prints a repo / remote / clone / webhook-delivery URL must
// run it through URLCredentials first to avoid leaking a token into the logs.
package redact

import (
	"net/url"
	"strings"
)

// URLCredentials returns raw with any userinfo (user, user:password or a bare
// token) replaced by "***". When raw does not parse as a URL or carries no
// userinfo it is returned unchanged, so non-URL strings and URLs without
// credentials pass through byte-identical.
func URLCredentials(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return raw
	}
	u.User = url.User("***")
	// net/url percent-encodes '*' inside userinfo; the replace restores the
	// literal asterisks so the redacted URL stays readable in logs.
	return strings.Replace(u.String(), "%2A%2A%2A", "***", 1)
}
