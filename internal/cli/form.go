// internal/cli/form.go
package cli

import (
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

// formRecipeFlags holds the `config set` flags of a sign-in recipe (--auth form).
type formRecipeFlags struct {
	loginPagePath     *string
	hiddenFields      *string
	loginPostPath     *string
	loginFormat       *string
	usernameField     *string
	passwordField     *string
	sessionKind       *string
	sessionCookies    *string
	tokenJSONField    *string
	tokenStorage      *string
	tokenStorageValue *string
	tokenHeader       *string
	loginHost         *string
	signedInCheckPath *string
	signOutPath       *string
	maxSession        *string
	maxTokenLife      *string
	singleSession     *bool
	cognitoPoolID     *string
	cognitoClientID   *string
	browserHosts      *string
	tokenStorageExtra storedValueFlags
}

// storedValueFlags collects the repeatable --token-storage-extra flag.
type storedValueFlags []string

func (s *storedValueFlags) String() string { return strings.Join(*s, ", ") }

func (s *storedValueFlags) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// parse turns each "local:<key>=<value>" or "session:<key>=<value>" into a StoredValue.
func (s storedValueFlags) parse() ([]creds.StoredValue, error) {
	var out []creds.StoredValue
	for _, raw := range s {
		area, rest, okArea := strings.Cut(raw, ":")
		key, value, okKey := strings.Cut(rest, "=")
		if !okArea || !okKey {
			return nil, fmt.Errorf("--token-storage-extra must be local:<key>=<value> or session:<key>=<value>")
		}
		out = append(out, creds.StoredValue{Storage: strings.TrimSpace(area), Key: strings.TrimSpace(key), Value: value})
	}
	return out, nil
}

// formFlagNames lists the recipe flags, to refuse them without --auth form.
var formFlagNames = []string{
	"login-page-path", "hidden-fields", "login-post-path", "login-format", "username-field",
	"password-field", "session-kind", "session-cookies", "token-json-field", "token-storage",
	"token-storage-value", "token-header", "login-host", "signed-in-check-path",
	"sign-out-path", "max-session", "max-token-life", "single-session",
	"cognito-user-pool-id", "cognito-client-id", "token-storage-extra", "browser-hosts",
}

func defineFormRecipeFlags(fs *flag.FlagSet) *formRecipeFlags {
	f := &formRecipeFlags{
		loginPagePath:     fs.String("login-page-path", "", "form: page fetched first to copy --hidden-fields from (optional)"),
		hiddenFields:      fs.String("hidden-fields", "", "form: comma-separated hidden form fields copied from the login page (e.g. an anti-forgery token)"),
		loginPostPath:     fs.String("login-post-path", "", "form: path the login is POSTed to (required without --cognito-user-pool-id)"),
		loginFormat:       fs.String("login-format", "", "form: login body format, form or json (required without --cognito-user-pool-id)"),
		usernameField:     fs.String("username-field", "", "form: login field that carries the username (required without --cognito-user-pool-id)"),
		passwordField:     fs.String("password-field", "", "form: login field that carries the password (required without --cognito-user-pool-id)"),
		sessionKind:       fs.String("session-kind", "", "form: what a sign-in returns, cookie or token (required)"),
		sessionCookies:    fs.String("session-cookies", "", "form, cookie kind: comma-separated session cookie names to return"),
		tokenJSONField:    fs.String("token-json-field", "", "form, token kind: dotted path of the token in the login answer (e.g. data.token)"),
		tokenStorage:      fs.String("token-storage", "", "form, token kind: where pages keep the token: local:<key>, session:<key> or cookie:<name>"),
		tokenStorageValue: fs.String("token-storage-value", "", "form, token kind: stored value template with ${token} (default: the bare token)"),
		tokenHeader:       fs.String("token-header", "", "form, token kind: how the token is presented, 'Name: template with ${token}'"),
		loginHost:         fs.String("login-host", "", "form: host[:port] of the login and sign-out requests, when not the base URL's host"),
		signedInCheckPath: fs.String("signed-in-check-path", "", "form: path that answers 2xx only when signed in (required)"),
		signOutPath:       fs.String("sign-out-path", "", "form: path that ends a session (POST); required for the cookie kind"),
		maxSession:        fs.String("max-session", "", "form: longest session, a duration up to 4h (default 60m)"),
		maxTokenLife:      fs.String("max-token-life", "", "form: longest life of a token that cannot be signed out, up to 24h (default --max-session)"),
		singleSession:     fs.Bool("single-session", true, "form: allow one live session at a time (default true; set false only if the application allows parallel sessions)"),
		cognitoPoolID:     fs.String("cognito-user-pool-id", "", "form, Amazon Cognito: user pool id, <region>_<id>; signs in with SRP in place of a login form"),
		cognitoClientID:   fs.String("cognito-client-id", "", "form, Amazon Cognito: public app client id that allows USER_SRP_AUTH"),
		browserHosts:      fs.String("browser-hosts", "", "form: comma-separated hosts the platform's browser may reach through this connector on port 443 while signed in (opt-in; see docs/setup.md)"),
	}
	fs.Var(&f.tokenStorageExtra, "token-storage-extra", "form, token kind: one more stored value, local:<key>=<value> or session:<key>=<value>, with ${token}, ${signed_in_at_ms} or ${expires_in} (repeatable)")
	return f
}

// build returns the recipe for --auth form, or nil for any other mode. A recipe flag used
// without --auth form is refused, so a typo cannot silently drop a setting.
func (f *formRecipeFlags) build(fs *flag.FlagSet, auth string) (*creds.FormRecipe, error) {
	if auth != creds.AuthForm {
		if used := usedFlag(fs, formFlagNames); used != "" {
			return nil, fmt.Errorf("--%s is only valid with --auth form", used)
		}
		return nil, nil
	}
	single := *f.singleSession
	extra, err := f.tokenStorageExtra.parse()
	if err != nil {
		return nil, err
	}
	r := &creds.FormRecipe{
		LoginPagePath:     strings.TrimSpace(*f.loginPagePath),
		HiddenFields:      splitCommaList(*f.hiddenFields),
		LoginPostPath:     strings.TrimSpace(*f.loginPostPath),
		LoginFormat:       strings.TrimSpace(*f.loginFormat),
		UsernameField:     strings.TrimSpace(*f.usernameField),
		PasswordField:     strings.TrimSpace(*f.passwordField),
		SessionKind:       strings.TrimSpace(*f.sessionKind),
		SessionCookies:    splitCommaList(*f.sessionCookies),
		TokenJSONField:    strings.TrimSpace(*f.tokenJSONField),
		TokenStorage:      strings.TrimSpace(*f.tokenStorage),
		TokenStorageValue: *f.tokenStorageValue,
		TokenHeader:       strings.TrimSpace(*f.tokenHeader),
		LoginHost:         strings.TrimSpace(*f.loginHost),
		SignedInCheckPath: strings.TrimSpace(*f.signedInCheckPath),
		SignOutPath:       strings.TrimSpace(*f.signOutPath),
		MaxSession:        strings.TrimSpace(*f.maxSession),
		MaxTokenLife:      strings.TrimSpace(*f.maxTokenLife),
		SingleSession:     &single,
		TokenStorageExtra: extra,
		BrowserHosts:      splitCommaList(strings.ToLower(*f.browserHosts)),
	}
	pool, client := strings.TrimSpace(*f.cognitoPoolID), strings.TrimSpace(*f.cognitoClientID)
	if pool != "" || client != "" {
		r.Cognito = &creds.CognitoLogin{UserPoolID: pool, ClientID: client}
	}
	if err := r.Validate(); err != nil {
		return nil, fmt.Errorf("sign-in recipe: %w", err)
	}
	return r, nil
}

// usedFlag returns the first of names that was set on the command line, or "".
func usedFlag(fs *flag.FlagSet, names []string) string {
	set := map[string]bool{}
	fs.Visit(func(fl *flag.Flag) { set[fl.Name] = true })
	for _, n := range names {
		if set[n] {
			return n
		}
	}
	return ""
}

// printFormRecipe prints the recipe's settings, one per line, after prefix (a format with
// one %s for the indent column). None of them is secret; the password is never printed.
func printFormRecipe(w io.Writer, prefix string, r *creds.FormRecipe) {
	if r == nil {
		return
	}
	line := func(label, value string) {
		if value != "" {
			fmt.Fprintf(w, prefix+"%s: %s\n", "", label, value)
		}
	}
	if r.Cognito != nil {
		line("login", "Amazon Cognito SRP, user pool "+r.Cognito.UserPoolID)
		line("cognito-client-id", r.Cognito.ClientID)
	} else {
		line("login", strings.TrimSpace(r.LoginFormat+" POST "+r.LoginPostPath))
	}
	line("login-page-path", r.LoginPagePath)
	line("hidden-fields", strings.Join(r.HiddenFields, ", "))
	line("username-field", r.UsernameField)
	line("password-field", r.PasswordField)
	line("login-host", r.LoginHost)
	line("session-kind", r.SessionKind)
	line("session-cookies", strings.Join(r.SessionCookies, ", "))
	line("token-json-field", r.TokenJSONField)
	line("token-storage", r.TokenStorage)
	line("token-storage-value", r.TokenStorageValue)
	line("token-header", r.TokenHeader)
	for _, v := range r.TokenStorageExtra {
		line("token-storage-extra", v.Storage+":"+v.Key+"="+v.Value)
	}
	line("signed-in-check-path", r.SignedInCheckPath)
	line("sign-out-path", r.SignOutPath)
	line("max-session", r.MaxSessionDuration().String())
	if r.SessionKind == creds.SessionKindToken {
		line("max-token-life", r.MaxTokenLifeDuration().String())
	}
	line("single-session", fmt.Sprint(r.IsSingleSession()))
	line("browser-hosts", strings.Join(r.BrowserHosts, ", "))
}

// droppedRecipeSettings names the optional recipe settings that old had and new lacks.
// `config set` replaces a whole entry, so a password rotation that omits one of them
// would otherwise revert it unnoticed.
func droppedRecipeSettings(old, new *creds.FormRecipe) []string {
	var dropped []string
	check := func(flagName, before, after string) {
		if before != "" && after == "" {
			dropped = append(dropped, flagName)
		}
	}
	check("login-page-path", old.LoginPagePath, new.LoginPagePath)
	check("hidden-fields", strings.Join(old.HiddenFields, ","), strings.Join(new.HiddenFields, ","))
	check("login-host", old.LoginHost, new.LoginHost)
	check("token-storage-value", old.TokenStorageValue, new.TokenStorageValue)
	check("sign-out-path", old.SignOutPath, new.SignOutPath)
	check("max-session", old.MaxSession, new.MaxSession)
	check("max-token-life", old.MaxTokenLife, new.MaxTokenLife)
	check("browser-hosts", strings.Join(old.BrowserHosts, ","), strings.Join(new.BrowserHosts, ","))
	dropped = append(dropped, droppedStoredValues(old.TokenStorageExtra, new.TokenStorageExtra)...)
	if old.Cognito != nil && new.Cognito == nil {
		dropped = append(dropped, "cognito-user-pool-id")
	}
	if old.SingleSession != nil && new.SingleSession == nil {
		dropped = append(dropped, "single-session")
	}
	return dropped
}

// droppedStoredValues names each extra stored value whose storage:key the new recipe no
// longer has, as "token-storage-extra <storage>:<key>".
func droppedStoredValues(old, new []creds.StoredValue) []string {
	kept := map[string]bool{}
	for _, v := range new {
		kept[v.Storage+":"+v.Key] = true
	}
	var dropped []string
	for _, v := range old {
		if !kept[v.Storage+":"+v.Key] {
			dropped = append(dropped, "token-storage-extra "+v.Storage+":"+v.Key)
		}
	}
	return dropped
}
