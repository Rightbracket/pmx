package config

import (
	"errors"
	"testing"
)

// testParams keeps argon2 cheap in tests. Verification reads the parameters
// from the hash itself, so production code paths are unchanged.
var testParams = HashParams{MemoryKiB: 64, Time: 1, Threads: 1}

func mustHash(t testing.TB, secret string) string {
	t.Helper()
	h, err := HashSecret(secret, testParams)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

const (
	codeTriage    = "pmc_triage"
	codeAssistant = "pmc_assistant"
	codeOwner     = "pmc_owner"
)

func matrixConfig(t testing.TB) *Config {
	t.Helper()
	yes := true
	c := Builtin()
	c.Accounts["me"] = Account{BridgeUser: "me@example.invalid"}
	c.Profiles["triage"] = &Profile{
		Extends: "default", CodeHash: mustHash(t, codeTriage),
		Allow: List(CapMailRead, CapFlag, CapMove), Accounts: List("me"),
	}
	c.Profiles["assistant"] = &Profile{
		Extends: "triage", CodeHash: mustHash(t, codeAssistant), Allow: List("+" + CapDraft),
	}
	c.Profiles["owner"] = &Profile{
		CodeHash: mustHash(t, codeOwner), Allow: List(CapAll), Accounts: List("me"), InteractiveOnly: &yes,
	}
	if err := c.Validate(); err != nil {
		t.Fatal(err)
	}
	return c
}

// TestResolveMatrix covers each precedence rule and each fail-closed case of
// DESIGN.md §7.3 to §7.5.
func TestResolveMatrix(t *testing.T) {
	c := matrixConfig(t)
	const envPath = "/work/.pmx.env"
	fileSrc := "file:" + envPath

	type file struct{ profile, code string }
	cases := []struct {
		name        string
		flag        string
		envProfile  string
		envCode     string
		file        *file
		interactive bool
		typed       string // what the person types at the prompt
		promptErr   error

		wantProfile    string
		wantProfileSrc string
		wantCodeSrc    string
		wantReason     string // set when resolution must fail
		wantPrompted   bool
	}{
		// --- profile name precedence ---
		{name: "nothing set selects default",
			wantProfile: "default", wantProfileSrc: SourceDefault, wantCodeSrc: SourceNone},
		{name: "flag beats env and file",
			flag: "triage", envProfile: "assistant", envCode: codeTriage, file: &file{"owner", ""},
			wantProfile: "triage", wantProfileSrc: SourceFlag, wantCodeSrc: SourceEnv},
		{name: "env beats file",
			envProfile: "triage", envCode: codeTriage, file: &file{"assistant", ""},
			wantProfile: "triage", wantProfileSrc: SourceEnv, wantCodeSrc: SourceEnv},
		{name: "file used when flag and env are unset",
			file:        &file{"triage", codeTriage},
			wantProfile: "triage", wantProfileSrc: fileSrc, wantCodeSrc: fileSrc},
		{name: "file without profile leaves default",
			file:        &file{"", codeTriage},
			wantProfile: "default", wantProfileSrc: SourceDefault, wantCodeSrc: SourceNone},

		// --- access code precedence ---
		{name: "code from env beats code from file",
			flag: "triage", envCode: codeTriage, file: &file{"", "pmc_wrong"},
			wantProfile: "triage", wantProfileSrc: SourceFlag, wantCodeSrc: SourceEnv},
		{name: "wrong code in env is not rescued by a right code in file",
			flag: "triage", envCode: "pmc_wrong", file: &file{"", codeTriage},
			wantReason: ReasonCodeWrong, wantCodeSrc: SourceEnv},
		{name: "code from file when env has none",
			flag: "triage", file: &file{"", codeTriage},
			wantProfile: "triage", wantProfileSrc: SourceFlag, wantCodeSrc: fileSrc},
		{name: "profile from env, code from file",
			envProfile: "assistant", file: &file{"", codeAssistant},
			wantProfile: "assistant", wantProfileSrc: SourceEnv, wantCodeSrc: fileSrc},
		{name: "prompt is the last resort on a TTY",
			flag: "triage", interactive: true, typed: codeTriage,
			wantProfile: "triage", wantProfileSrc: SourceFlag, wantCodeSrc: SourcePrompt, wantPrompted: true},
		{name: "no prompt when env supplies the code",
			flag: "triage", envCode: codeTriage, interactive: true, typed: "unused",
			wantProfile: "triage", wantProfileSrc: SourceFlag, wantCodeSrc: SourceEnv},

		// --- fail closed: never fall back to default ---
		{name: "missing code without TTY fails",
			flag: "triage", wantReason: ReasonCodeMissing, wantCodeSrc: SourceNone},
		{name: "missing code from file-selected profile fails",
			file: &file{"triage", ""}, wantReason: ReasonCodeMissing, wantCodeSrc: SourceNone},
		{name: "empty answer at prompt fails",
			flag: "triage", interactive: true, typed: "",
			wantReason: ReasonCodeMissing, wantCodeSrc: SourcePrompt, wantPrompted: true},
		{name: "prompt error fails",
			flag: "triage", interactive: true, promptErr: errors.New("ctrl-c"),
			wantReason: ReasonCodeMissing, wantCodeSrc: SourcePrompt, wantPrompted: true},
		{name: "wrong code at prompt fails",
			flag: "triage", interactive: true, typed: "pmc_wrong",
			wantReason: ReasonCodeWrong, wantCodeSrc: SourcePrompt, wantPrompted: true},
		{name: "wrong code in file fails",
			file: &file{"triage", "pmc_wrong"}, wantReason: ReasonCodeWrong, wantCodeSrc: fileSrc},
		{name: "unknown profile from flag fails",
			flag: "nosuch", envCode: codeTriage, wantReason: ReasonUnknownProfile, wantCodeSrc: SourceNone},
		{name: "unknown profile from env fails",
			envProfile: "nosuch", wantReason: ReasonUnknownProfile, wantCodeSrc: SourceNone},
		{name: "unknown profile from file fails",
			file: &file{"nosuch", codeTriage}, wantReason: ReasonUnknownProfile, wantCodeSrc: SourceNone},

		// --- a code only unlocks its own profile ---
		{name: "another profile's code is rejected",
			flag: "assistant", envCode: codeTriage, wantReason: ReasonCodeWrong, wantCodeSrc: SourceEnv},
		{name: "child does not inherit the parent's code",
			flag: "assistant", file: &file{"triage", codeTriage}, wantReason: ReasonCodeWrong, wantCodeSrc: fileSrc},
		{name: "parent is not unlocked by the child's code",
			flag: "triage", envCode: codeAssistant, wantReason: ReasonCodeWrong, wantCodeSrc: SourceEnv},
		{name: "flag profile with a file meant for another profile",
			flag: "triage", file: &file{"assistant", codeAssistant}, wantReason: ReasonCodeWrong, wantCodeSrc: fileSrc},

		// --- default profile ---
		{name: "default ignores any code that is lying around",
			envCode: "pmc_garbage", file: &file{"", "pmc_other"},
			wantProfile: "default", wantProfileSrc: SourceDefault, wantCodeSrc: SourceNone},
		{name: "default chosen explicitly needs no code",
			flag: "default", wantProfile: "default", wantProfileSrc: SourceFlag, wantCodeSrc: SourceNone},
		{name: "explicit default beats a file profile",
			flag: "default", file: &file{"triage", codeTriage},
			wantProfile: "default", wantProfileSrc: SourceFlag, wantCodeSrc: SourceNone},

		// --- interactive_only ---
		{name: "interactive_only refuses a correct code from env",
			flag: "owner", envCode: codeOwner, wantReason: ReasonInteractiveOnly, wantCodeSrc: SourceNone},
		{name: "interactive_only refuses a correct code from file",
			file: &file{"owner", codeOwner}, wantReason: ReasonInteractiveOnly, wantCodeSrc: SourceNone},
		{name: "interactive_only accepts the prompt",
			flag: "owner", interactive: true, typed: codeOwner,
			wantProfile: "owner", wantProfileSrc: SourceFlag, wantCodeSrc: SourcePrompt, wantPrompted: true},
		{name: "interactive_only prompts even when env has the code",
			flag: "owner", envCode: codeOwner, interactive: true, typed: "pmc_wrong",
			wantReason: ReasonCodeWrong, wantCodeSrc: SourcePrompt, wantPrompted: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := map[string]string{"PMX_PROFILE": tc.envProfile, "PMX_ACCESS_CODE": tc.envCode}
			prompted := false
			in := Inputs{
				FlagProfile: tc.flag,
				Getenv:      func(k string) string { return env[k] },
				Interactive: tc.interactive,
				PromptCode: func(string) (string, error) {
					prompted = true
					return tc.typed, tc.promptErr
				},
			}
			if tc.file != nil {
				in.EnvFile = &EnvFile{Path: envPath, Profile: tc.file.profile, Code: tc.file.code}
			}
			res, rerr := Resolve(c, in)

			if prompted != tc.wantPrompted {
				t.Errorf("prompted = %v, want %v", prompted, tc.wantPrompted)
			}
			if tc.wantReason != "" {
				if rerr == nil {
					t.Fatalf("resolved to %q, want failure %q", res.Profile.Name, tc.wantReason)
				}
				if res != nil {
					t.Error("a failed resolution must not return a profile")
				}
				if rerr.Reason != tc.wantReason {
					t.Errorf("reason = %q, want %q (%s)", rerr.Reason, tc.wantReason, rerr.Message)
				}
				if rerr.CodeSource != tc.wantCodeSrc {
					t.Errorf("code source = %q, want %q", rerr.CodeSource, tc.wantCodeSrc)
				}
				return
			}
			if rerr != nil {
				t.Fatalf("unexpected failure: %s (%s)", rerr.Reason, rerr.Message)
			}
			if res.Profile.Name != tc.wantProfile || res.ProfileSource != tc.wantProfileSrc || res.CodeSource != tc.wantCodeSrc {
				t.Errorf("got profile=%q src=%q code=%q; want profile=%q src=%q code=%q",
					res.Profile.Name, res.ProfileSource, res.CodeSource, tc.wantProfile, tc.wantProfileSrc, tc.wantCodeSrc)
			}
		})
	}
}

func TestResolveNilGetenvAndPrompt(t *testing.T) {
	c := matrixConfig(t)
	res, rerr := Resolve(c, Inputs{})
	if rerr != nil || res.Profile.Name != DefaultProfile {
		t.Fatalf("got %v, %v", res, rerr)
	}
	// Interactive but no prompt function must still fail closed.
	if _, rerr := Resolve(c, Inputs{FlagProfile: "triage", Interactive: true}); rerr == nil || rerr.Reason != ReasonCodeMissing {
		t.Fatalf("got %v", rerr)
	}
}

func TestSecrets(t *testing.T) {
	code, err := GenerateCode()
	if err != nil {
		t.Fatal(err)
	}
	other, _ := GenerateCode()
	if len(code) != len(CodePrefix)+26 || code[:4] != CodePrefix || code == other {
		t.Fatalf("bad code %q / %q", code, other)
	}
	h := mustHash(t, code)
	if !VerifySecret(h, code) {
		t.Error("right code rejected")
	}
	if VerifySecret(h, code+"x") || VerifySecret(h, "") {
		t.Error("wrong code accepted")
	}
	for _, bad := range []string{"", "plain", "$argon2i$v=19$m=64,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA",
		"$argon2id$v=19$m=999999999,t=1,p=1$c2FsdHNhbHQ$aGFzaGhhc2hoYXNoaGFzaA", "$argon2id$v=19$m=64,t=1,p=1$$"} {
		if VerifySecret(bad, code) {
			t.Errorf("malformed hash %q matched", bad)
		}
	}
	prod, err := HashSecret(code, DefaultHashParams)
	if err != nil || !VerifySecret(prod, code) {
		t.Error("production parameters do not round-trip")
	}
}
