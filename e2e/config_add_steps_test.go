package e2e

// configAddSteps returns the ordered PTY answers for `jms config add`:
// host, username, hidden password, hidden confirmation, optional hidden OTP
// secret. Prompt matching is case-insensitive and keyword-based so minor
// wording differences do not break the driver; the actual prompt strings are
// verified against cmd/ when the CLI lands.
func configAddSteps(lv liveCreds) []ptyStep {
	return []ptyStep{
		{waitAny: []string{"Host"}, send: lv.host},
		{waitAny: []string{"Username"}, send: lv.username},
		{waitAny: []string{"Password"}, send: lv.password},
		{waitAny: []string{"Repeat", "Confirm", "Retype", "Re-enter", "again"}, send: lv.password},
		{waitAny: []string{"OTP", "MFA", "secret"}, send: lv.otp},
	}
}
