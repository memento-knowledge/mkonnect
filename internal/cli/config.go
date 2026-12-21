// internal/cli/config.go
package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/memento-knowledge/mkonnect/internal/creds"
)

const defaultCredsFile = "/data/credentials.json"

func credsPath() string {
	if p := os.Getenv("CREDS_FILE"); p != "" {
		return p
	}
	return defaultCredsFile
}

// Run dispatches CLI subcommands for the `connector` binary. stdin supplies the token for
// `config set --token-stdin`; output is written to w.
func Run(args []string, stdin io.Reader, w io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: connector <config|status> [args...]")
	}
	switch args[0] {
	case "config":
		return runConfig(args[1:], stdin, w)
	case "status":
		return runStatus(args[1:], w)
	default:
		return fmt.Errorf("unknown command: %q", args[0])
	}
}

func runConfig(args []string, stdin io.Reader, w io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: connector config <set|list|remove> [args...]")
	}
	switch args[0] {
	case "set":
		return runConfigSet(args[1:], stdin, w)
	case "list":
		return runConfigList(w)
	case "remove":
		return runConfigRemove(args[1:], w)
	default:
		return fmt.Errorf("unknown config subcommand: %q", args[0])
	}
}

func runConfigSet(args []string, stdin io.Reader, w io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: connector config set <plugin> --base-url <url> [--auth bearer|basic|form --token-stdin [--username <username>] [sign-in recipe flags for form]]")
	}
	plugin := args[0]
	fs := flag.NewFlagSet("config set", flag.ContinueOnError)
	fs.SetOutput(w)
	baseURL := fs.String("base-url", "", "Base URL of the plugin service (required)")
	auth := fs.String("auth", "", "Auth type: bearer, basic, or form (a sign-in-only tool)")
	username := fs.String("username", "", "Username for basic or form auth")
	// Keep --token defined only to return a clear, secret-safe error to callers of
	// older releases. Tokens are intentionally never accepted through command args.
	fs.String("token", "", "Unsupported; use --token-stdin")
	tokenStdin := fs.Bool("token-stdin", false, "Read the token from stdin")
	stripHeaders := fs.String("strip-headers", "", "Comma-separated extra inbound headers to strip before forwarding, in addition to the credential-header defaults applied when a local credential is used")
	stripQueryParams := fs.String("strip-query-params", "", "Comma-separated extra inbound URL query-parameter names to strip before forwarding, in addition to the credential-parameter defaults applied when a local credential is used")
	caBundle := fs.String("ca-bundle", "", "Absolute path to a PEM file of additional root CA(s) to trust for this plugin's upstream TLS (added to the system trust store; never disables verification)")
	upstreamTimeout := fs.String("upstream-timeout", "", "Per-plugin upstream request timeout as a Go duration with a unit (e.g. 30s, 2m), between 1s and 10m; omit to use the connector default (10s). Applies only to forwarded requests, not the test-connection probe")
	recipe := defineFormRecipeFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	tokenFlagUsed := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "token" {
			tokenFlagUsed = true
		}
	})
	if tokenFlagUsed {
		return errors.New("--token is not supported; pass the token through stdin with --token-stdin")
	}
	if *baseURL == "" {
		return errors.New("--base-url is required")
	}
	u, err := url.Parse(*baseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("--base-url must be an absolute http or https URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("--base-url must not include userinfo, query parameters, or fragments")
	}
	switch *auth {
	case "", "bearer", "basic", creds.AuthForm:
	default:
		return fmt.Errorf("unsupported auth type: %q (supported: 'bearer', 'basic', 'form')", *auth)
	}
	formRecipe, err := recipe.build(fs, *auth)
	if err != nil {
		return err
	}
	switch *auth {
	case "":
		if *tokenStdin {
			return errors.New("--token-stdin requires --auth bearer, basic or form")
		}
		if *username != "" {
			return errors.New("--username requires --auth basic or form")
		}
	case "bearer":
		if !*tokenStdin {
			return errors.New("--auth bearer requires --token-stdin")
		}
		if *username != "" {
			return errors.New("--username is only valid with --auth basic or form")
		}
	case "basic":
		if *username == "" {
			return errors.New("--auth basic requires --username")
		}
		if strings.Contains(*username, ":") {
			return errors.New("--username must not contain ':' for basic auth")
		}
		if !*tokenStdin {
			return errors.New("--auth basic requires --token-stdin")
		}
	case creds.AuthForm:
		if *username == "" {
			return errors.New("--auth form requires --username")
		}
		if !*tokenStdin {
			return errors.New("--auth form requires --token-stdin (the password)")
		}
		if u.Scheme != "https" {
			return errors.New("--auth form requires an https --base-url")
		}
	}

	var tokenVal string
	if *tokenStdin {
		b, err := io.ReadAll(stdin)
		if err != nil {
			return fmt.Errorf("read token from stdin: %w", err)
		}
		// Trim a trailing newline so `echo tok | ... --token-stdin` works cleanly.
		tokenVal = strings.TrimRight(string(b), "\r\n")
		if tokenVal == "" {
			return errors.New("--token-stdin was set but stdin was empty")
		}
		if err := creds.ValidateSecretLength(*auth, tokenVal); err != nil {
			return err
		}
	}

	// A CA bundle path, if given, must be absolute (the daemon resolves it with its own
	// working directory). Check before opening the store so an invalid invocation fails
	// fast without any store side effect.
	newCABundle := strings.TrimSpace(*caBundle)
	if newCABundle != "" && !filepath.IsAbs(newCABundle) {
		return errors.New("--ca-bundle must be an absolute path")
	}

	// Store the operator's literal timeout verbatim so the file and the CLI stay symmetric;
	// creds.Credential.Validate is the single source of truth for its form and bounds, and
	// rejects the entry below if it is malformed or out of range.
	newUpstreamTimeout := strings.TrimSpace(*upstreamTimeout)

	store, err := creds.New(credsPath())
	if err != nil {
		return fmt.Errorf("open creds store: %w", err)
	}

	// `config set` replaces the whole entry. Warn if that would silently drop a previously
	// configured setting (a strip-headers, strip-query-params, or CA-bundle security control,
	// or a non-default upstream timeout) when the flag is omitted — e.g. during a routine token
	// rotation. The timeout is a reliability setting, not a security boundary, but reverting it
	// to the 10s default unnoticed is equally surprising, so it is warned about too.
	newStrip := splitCommaList(*stripHeaders)
	newStripQuery := splitCommaList(*stripQueryParams)
	if existing, had := store.Get(plugin); had {
		if len(existing.StripHeaders) > 0 && len(newStrip) == 0 {
			fmt.Fprintf(w, "Warning: cleared the previously configured strip-headers for %q; re-pass --strip-headers to keep them.\n", plugin)
		}
		if len(existing.StripQueryParams) > 0 && len(newStripQuery) == 0 {
			fmt.Fprintf(w, "Warning: cleared the previously configured strip-query-params for %q; re-pass --strip-query-params to keep them.\n", plugin)
		}
		if existing.CABundle != "" && newCABundle == "" {
			fmt.Fprintf(w, "Warning: cleared the previously configured ca-bundle for %q; re-pass --ca-bundle to keep it.\n", plugin)
		}
		if existing.UpstreamTimeout != "" && newUpstreamTimeout == "" {
			fmt.Fprintf(w, "Warning: cleared the previously configured upstream-timeout for %q; re-pass --upstream-timeout to keep it.\n", plugin)
		}
		if existing.Form != nil && formRecipe == nil {
			fmt.Fprintf(w, "Warning: cleared the previously configured sign-in recipe for %q; re-pass --auth form and its flags to keep it.\n", plugin)
		}
		if existing.Form != nil && formRecipe != nil {
			for _, flagName := range droppedRecipeSettings(existing.Form, formRecipe) {
				fmt.Fprintf(w, "Warning: cleared the previously configured %s for %q; re-pass --%s to keep it.\n", flagName, plugin, flagName)
			}
		}
	}
	if err := store.Set(plugin, creds.Credential{
		BaseURL:          *baseURL,
		Auth:             *auth,
		Username:         *username,
		Token:            tokenVal,
		StripHeaders:     newStrip,
		StripQueryParams: newStripQuery,
		CABundle:         newCABundle,
		UpstreamTimeout:  newUpstreamTimeout,
		Form:             formRecipe,
	}); err != nil {
		return fmt.Errorf("save credential: %w", err)
	}
	fmt.Fprintf(w, "Credential for %q saved.\n", plugin)
	printReloadReminder(w)
	return nil
}

// splitCommaList parses a comma-separated flag value (e.g. --strip-headers,
// --strip-query-params) into a trimmed, empty-free list (nil when none are given).
func splitCommaList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if h := strings.TrimSpace(part); h != "" {
			out = append(out, h)
		}
	}
	return out
}

// printReloadReminder tells the operator that an already-running connector must be reloaded
// to pick up a credential change. The daemon caches credentials in memory and only re-reads
// them on SIGHUP or restart, so a bare "saved"/"removed" can read as "done" when the running
// connector is in fact still using the old value (issue #19). Phrased conditionally so it is
// also correct during first-time setup, before any connector is running.
func printReloadReminder(w io.Writer) {
	fmt.Fprintln(w, "A running connector caches credentials in memory; reload it to apply this change:")
	fmt.Fprintln(w, "  Docker:      docker kill -s HUP <container>")
	fmt.Fprintln(w, "  Kubernetes:  kubectl rollout restart deployment/mkonnect")
	fmt.Fprintln(w, "See docs/setup.md (\"Applying changes\").")
}

func runConfigList(w io.Writer) error {
	store, err := creds.New(credsPath())
	if err != nil {
		return fmt.Errorf("open creds store: %w", err)
	}
	list := store.List()
	if len(list) == 0 {
		fmt.Fprintln(w, "No plugins configured.")
		return nil
	}
	fmt.Fprintf(w, "%-20s  %-40s  %s\n", "PLUGIN", "BASE URL", "AUTH")
	names := make([]string, 0, len(list))
	for name := range list {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cred := list[name]
		auth := "(none)"
		if cred.Auth == "bearer" || cred.Auth == "basic" || cred.Auth == creds.AuthForm {
			auth = cred.Auth + " ***"
		}
		fmt.Fprintf(w, "%-20s  %-40s  %s\n", name, cred.BaseURL, auth)
		if len(cred.StripHeaders) > 0 {
			fmt.Fprintf(w, "%-20s  strip-headers: %s\n", "", strings.Join(cred.StripHeaders, ", "))
		}
		if len(cred.StripQueryParams) > 0 {
			fmt.Fprintf(w, "%-20s  strip-query-params: %s\n", "", strings.Join(cred.StripQueryParams, ", "))
		}
		if cred.CABundle != "" {
			fmt.Fprintf(w, "%-20s  ca-bundle: %s\n", "", cred.CABundle)
		}
		if cred.UpstreamTimeout != "" {
			fmt.Fprintf(w, "%-20s  upstream-timeout: %s\n", "", cred.UpstreamTimeout)
		}
		printFormRecipe(w, "%-20s  ", cred.Form)
	}
	return nil
}

func runConfigRemove(args []string, w io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: connector config remove <plugin>")
	}
	plugin := args[0]
	store, err := creds.New(credsPath())
	if err != nil {
		return fmt.Errorf("open creds store: %w", err)
	}
	if err := store.Remove(plugin); err != nil {
		return fmt.Errorf("remove credential: %w", err)
	}
	fmt.Fprintf(w, "Credential for %q removed.\n", plugin)
	printReloadReminder(w)
	return nil
}

func runStatus(_ []string, w io.Writer) error {
	store, err := creds.New(credsPath())
	if err != nil {
		return fmt.Errorf("open creds store: %w", err)
	}
	list := store.List()
	fmt.Fprintln(w, "=== Configured plugins ===")
	if len(list) == 0 {
		fmt.Fprintln(w, "  (none)")
	}
	names := make([]string, 0, len(list))
	for name := range list {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		cred := list[name]
		authDesc := "no auth"
		if cred.Auth == "bearer" || cred.Auth == "basic" {
			authDesc = cred.Auth
		}
		if cred.Auth == creds.AuthForm {
			authDesc = "form, sign-in only"
		}
		fmt.Fprintf(w, "  %-20s  %s  [%s]\n", name, cred.BaseURL, authDesc)
		if len(cred.StripHeaders) > 0 {
			fmt.Fprintf(w, "  %-20s  strip-headers: %s\n", "", strings.Join(cred.StripHeaders, ", "))
		}
		if len(cred.StripQueryParams) > 0 {
			fmt.Fprintf(w, "  %-20s  strip-query-params: %s\n", "", strings.Join(cred.StripQueryParams, ", "))
		}
		if cred.CABundle != "" {
			fmt.Fprintf(w, "  %-20s  ca-bundle: %s\n", "", cred.CABundle)
		}
		if cred.UpstreamTimeout != "" {
			fmt.Fprintf(w, "  %-20s  upstream-timeout: %s\n", "", cred.UpstreamTimeout)
		}
		printFormRecipe(w, "  %-20s  ", cred.Form)
	}
	fmt.Fprintln(w, "\nBridge connection status is visible in the Memento portal.")
	return nil
}
