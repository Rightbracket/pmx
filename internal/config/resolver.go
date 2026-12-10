package config

import "fmt"

// Where a profile name or access code came from. File sources are reported
// as "file:<path>".
const (
	SourceFlag    = "flag"
	SourceEnv     = "env"
	SourceDefault = "default"
	SourcePrompt  = "prompt"
	SourceNone    = "none"
)

func sourceFile(path string) string { return "file:" + path }

// Inputs are everything profile resolution may look at (DESIGN.md §7.3).
type Inputs struct {
	FlagProfile string
	Getenv      func(string) string
	EnvFile     *EnvFile // discovered .pmx.env, or nil
	Interactive bool     // stdin and stderr are both TTYs
	// PromptCode asks the person for a profile's access code.
	PromptCode func(profile string) (string, error)
}

// Resolution is the outcome of profile resolution.
type Resolution struct {
	Profile       *Effective
	ProfileSource string
	CodeSource    string
}

// Reasons a resolution can fail. They go to the audit log.
const (
	ReasonUnknownProfile  = "unknown_profile"
	ReasonCodeMissing     = "code_missing"
	ReasonCodeWrong       = "code_wrong"
	ReasonInteractiveOnly = "interactive_only"
)

// ResolveError is a failed profile unlock. It always means exit 7; there is
// no fallback to the default profile.
type ResolveError struct {
	Reason        string
	Profile       string
	ProfileSource string
	CodeSource    string
	Message       string
	Hint          string
}

func (e *ResolveError) Error() string { return e.Message }

// Resolve picks the profile and checks its access code.
//
// The profile name and the code are resolved separately, each from the first
// source that sets it:
//
//	profile: --profile, PMX_PROFILE, .pmx.env, "default"
//	code:    PMX_ACCESS_CODE, .pmx.env, interactive prompt
//
// A code only unlocks the profile it was issued for, because it is checked
// against the selected profile's hash.
func Resolve(c *Config, in Inputs) (*Resolution, *ResolveError) {
	getenv := in.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}

	name, nameSrc := DefaultProfile, SourceDefault
	switch {
	case in.FlagProfile != "":
		name, nameSrc = in.FlagProfile, SourceFlag
	case getenv("PMX_PROFILE") != "":
		name, nameSrc = getenv("PMX_PROFILE"), SourceEnv
	case in.EnvFile != nil && in.EnvFile.Profile != "":
		name, nameSrc = in.EnvFile.Profile, sourceFile(in.EnvFile.Path)
	}

	fail := func(reason, codeSrc, hint, format string, args ...any) (*Resolution, *ResolveError) {
		return nil, &ResolveError{Reason: reason, Profile: name, ProfileSource: nameSrc, CodeSource: codeSrc,
			Message: fmt.Sprintf(format, args...), Hint: hint}
	}

	if _, ok := c.Profiles[name]; !ok {
		return fail(ReasonUnknownProfile, SourceNone, "run `pmx whoami` without a profile to see what you have",
			"profile %q does not exist", name)
	}
	eff, err := c.Effective(name)
	if err != nil {
		return fail(ReasonUnknownProfile, SourceNone, "", "profile %q is not usable: %v", name, err)
	}
	if name == DefaultProfile {
		// The default profile needs no code. A code that happens to be around
		// is not looked at.
		return &Resolution{Profile: eff, ProfileSource: nameSrc, CodeSource: SourceNone}, nil
	}

	code, codeSrc := "", SourceNone
	if !eff.InteractiveOnly {
		switch {
		case getenv("PMX_ACCESS_CODE") != "":
			code, codeSrc = getenv("PMX_ACCESS_CODE"), SourceEnv
		case in.EnvFile != nil && in.EnvFile.Code != "":
			code, codeSrc = in.EnvFile.Code, sourceFile(in.EnvFile.Path)
		}
	}
	if code == "" {
		if !in.Interactive || in.PromptCode == nil {
			if eff.InteractiveOnly {
				return fail(ReasonInteractiveOnly, SourceNone, "run this from a terminal",
					"profile %q is interactive_only: its access code is only accepted from a terminal prompt", name)
			}
			return fail(ReasonCodeMissing, SourceNone,
				"set PMX_ACCESS_CODE or put it in a .pmx.env file; pmx never falls back to the default profile",
				"profile %q needs an access code and none was supplied", name)
		}
		entered, err := in.PromptCode(name)
		if err != nil || CleanCode(entered) == "" {
			return fail(ReasonCodeMissing, SourcePrompt, "", "profile %q needs an access code and none was entered", name)
		}
		code, codeSrc = entered, SourcePrompt
	}
	if !VerifySecret(eff.CodeHash, CleanCode(code)) {
		return fail(ReasonCodeWrong, codeSrc, "a code only unlocks the profile it was issued for",
			"wrong access code for profile %q", name)
	}
	return &Resolution{Profile: eff, ProfileSource: nameSrc, CodeSource: codeSrc}, nil
}
