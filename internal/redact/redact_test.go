package redact

import "testing"

func TestURLCredentials(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "user_and_password",
			in:   "https://alice:s3cret@github.com/org/repo",
			want: "https://***@github.com/org/repo",
		},
		{
			name: "token_only_userinfo",
			in:   "https://ghp_abc123@github.com/org/repo",
			want: "https://***@github.com/org/repo",
		},
		{
			name: "no_userinfo",
			in:   "https://github.com/org/repo",
			want: "https://github.com/org/repo",
		},
		{
			name: "non_url",
			in:   "not a url at all",
			want: "not a url at all",
		},
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			// SCP-form SSH remotes do not parse as URL userinfo, so they pass
			// through unchanged. They are not a target of this redactor; the
			// case pins the behaviour.
			name: "ssh_scp_form",
			in:   "git@github.com:org/repo.git",
			want: "git@github.com:org/repo.git",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := URLCredentials(tc.in); got != tc.want {
				t.Errorf("URLCredentials(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
