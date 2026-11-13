// Command mountable mounts and manages Mountable filesystems. Run
// `mountable help` for the commands.
package main

import (
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"syscall"

	"github.com/writeitai/mountable"
)

const usage = `usage:
  mountable login                          sign in this machine (device flow)
  mountable logout
  mountable orgs list
  mountable fs list [--org ORG_ID]
  mountable fs create NAME [--spending-cap-cents N] [--mutations-per-minute N]
                       [--byte-quota BYTES] [--entry-quota N] [--org ORG_ID]
  mountable fs get FS_ID [--org ORG_ID]    the filesystem and its limits
  mountable fs update FS_ID [--spending-cap-cents N|none] [--mutations-per-minute N|none]
                       [--byte-quota BYTES] [--entry-quota N] [--org ORG_ID]
  mountable fs usage FS_ID [--org ORG_ID]
  mountable fs delete FS_ID [--org ORG_ID]  at once, with all its files
  mountable ticket create FS_ID [--ro] [--idempotency-key KEY] [--max-duration DURATION]
  mountable sessions list FS_ID [--org ORG_ID]
  mountable sessions revoke SESSION_ID
  mountable files write FS_ID PATH [--from FILE] [--if-match ETAG] [--if-none-match]
  mountable files read FS_ID PATH [--to FILE]
  mountable files delete FS_ID PATH [--if-match ETAG]
  mountable files list FS_ID [PATH] [--after NAME] [--limit N]
  mountable files changes FS_ID [--cursor CURSOR] [--wait SECONDS]
  mountable webhooks create FS_ID URL [--path-prefix PREFIX] [--org ORG_ID]
  mountable webhooks list FS_ID [--org ORG_ID]
  mountable webhooks delete FS_ID WEBHOOK_ID [--org ORG_ID]
  mountable webhooks rotate-secret FS_ID WEBHOOK_ID [--org ORG_ID]
  mountable webhooks enable FS_ID WEBHOOK_ID [--org ORG_ID]
  mountable api-keys create NAME [--expires-in-days N] [--filesystem FS_ID [--ro]] [--org ORG_ID]
  mountable api-keys list [--org ORG_ID]
  mountable api-keys revoke KEY_ID [--org ORG_ID]
  mountable s3-keys create FS_ID NAME [--ro] [--expires-in-days N] [--org ORG_ID]
  mountable s3-keys list FS_ID [--org ORG_ID]
  mountable s3-keys revoke FS_ID ACCESS_KEY_ID [--org ORG_ID]
  mountable grants list FS_ID [--org ORG_ID]
  mountable grants set FS_ID member|group|api_key PRINCIPAL_ID ro|rw [--org ORG_ID]
  mountable grants delete FS_ID GRANT_ID [--org ORG_ID]
  mountable mount [--ro] FS_ID DIR         mount with your login
  mountable mount --ticket-stdin DIR       mount with a ticket read from stdin
  mountable unmount DIR
  mountable mcp                            MCP server over stdio
  mountable version
  mountable licenses                       third-party licenses and notices

Every command takes --json: one JSON document on stdout (JSON lines for
mount; {"usage": …} for help), diagnostics on stderr. The exceptions are
mcp, whose stdout is the MCP protocol, and files read, which needs --to
with --json. Nothing prompts.

mount keeps stderr to "mountable:" lines: that it mounted (without
--json) and what needs attention. --verbose adds the mount engine's full
log, for debugging.

Limits (fs create, fs update): the API checks the ranges. With fs update,
none removes the spending cap (cents a month) or the mutation rate (none
by default); it needs at least one limit.

Keys: a management key (mtblm_) manages: filesystems (create, delete,
limits), API keys, S3 keys and grants. An API key (mtbl_) accesses files:
tickets, sessions, the files commands and webhooks. Both go in
MOUNTABLE_API_KEY; a person's login (an owner or admin) does either. A new
key's secret is printed once, alone on stdout (the API's object with
--json).

The files commands work without mounting, through a token session that
ends with the command. files read writes to stdout without --to.

Exit codes: 0 success, 1 error (API, network, mount or credentials),
2 wrong usage.

Environment:
  MOUNTABLE_API_KEY  an API key or a management key, used instead of the login
  MOUNTABLE_ORG      the organisation, when --org is not given
  MOUNTABLE_API_URL  the Mountable API (default %s)
`

// version is set at release build time: -ldflags "-X main.version=X.Y.Z".
var version = "dev"

func main() {
	takeOverSignals()
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run runs one command and returns its exit code.
func run(args []string, stdout, stderr io.Writer) int {
	o := &output{stdout: stdout, stderr: stderr}
	if len(args) == 0 {
		fmt.Fprintf(stderr, usage, defaultAPI)
		return 2
	}
	o.json = slices.Contains(args[1:], "--json") || slices.Contains(args[1:], "-json")
	if err := dispatch(o, args[0], args[1:]); err != nil {
		return o.fail(err)
	}
	return 0
}

func dispatch(o *output, command string, args []string) error {
	sub := func(names ...string) (string, []string) {
		if len(args) > 0 && slices.Contains(names, args[0]) {
			return args[0], args[1:]
		}
		return "", nil
	}
	switch command {
	case "help", "-h", "--help":
		text := fmt.Sprintf(usage, defaultAPI)
		return o.result(map[string]string{"usage": text}, func(w io.Writer) error {
			_, err := fmt.Fprint(w, text)
			return err
		})
	case "login":
		return simple(o, args, "login", func() (any, error) {
			return map[string]bool{"signed_in": true}, login(o.messages())
		})
	case "logout":
		return simple(o, args, "logout", func() (any, error) {
			return map[string]bool{"signed_out": true}, logout()
		})
	case "version":
		return simple(o, args, "version", func() (any, error) {
			if !o.json {
				printVersion(o.stdout)
			}
			return map[string]string{"version": version}, nil
		})
	case "licenses":
		return simple(o, args, "licenses", func() (any, error) {
			if !o.json {
				printLicenses(o.stdout)
			}
			return map[string]string{"notices": mountable.ThirdPartyNotices}, nil
		})
	case "unmount":
		f := newFlags("unmount DIR")
		dir, err := f.parse(args, 1)
		if err != nil {
			return err
		}
		if err := unmount(dir[0]); err != nil {
			return err
		}
		return o.result(map[string]string{"unmounted": dir[0]}, func(io.Writer) error { return nil })
	case "mount":
		return mountCommand(o, args)
	case "mcp":
		// stdout carries the MCP protocol, so --json changes nothing.
		if _, err := newFlags("mcp").parse(args, 0); err != nil {
			return err
		}
		return serveMCP()
	case "orgs":
		if name, rest := sub("list"); name != "" {
			return orgsList(o, rest)
		}
		return usageError("orgs list")
	case "fs":
		switch name, rest := sub("list", "create", "get", "update", "usage", "delete"); name {
		case "list":
			return fsList(o, rest)
		case "create":
			return fsCreate(o, rest)
		case "get":
			return fsGet(o, rest)
		case "update":
			return fsUpdate(o, rest)
		case "usage":
			return fsUsage(o, rest)
		case "delete":
			return fsDelete(o, rest)
		}
		return usageError("fs list | fs create NAME | fs get FS_ID | fs update FS_ID | fs usage FS_ID | fs delete FS_ID")
	case "ticket":
		if name, rest := sub("create"); name != "" {
			return ticketCreate(o, rest)
		}
		return usageError(ticketUsage)
	case "sessions":
		switch name, rest := sub("list", "revoke"); name {
		case "list":
			return sessionsList(o, rest)
		case "revoke":
			return sessionsRevoke(o, rest)
		}
		return usageError("sessions list FS_ID | sessions revoke SESSION_ID")
	case "files":
		switch name, rest := sub("write", "read", "delete", "list", "changes"); name {
		case "write":
			return filesWrite(o, rest)
		case "read":
			return filesRead(o, rest)
		case "delete":
			return filesDelete(o, rest)
		case "list":
			return filesList(o, rest)
		case "changes":
			return filesChanges(o, rest)
		}
		return usageError("files write | files read | files delete | files list | files changes")
	case "api-keys":
		switch name, rest := sub("create", "list", "revoke"); name {
		case "create":
			return apiKeysCreate(o, rest)
		case "list":
			return apiKeysList(o, rest)
		case "revoke":
			return apiKeysRevoke(o, rest)
		}
		return usageError("api-keys create NAME | api-keys list | api-keys revoke KEY_ID")
	case "s3-keys":
		switch name, rest := sub("create", "list", "revoke"); name {
		case "create":
			return s3KeysCreate(o, rest)
		case "list":
			return s3KeysList(o, rest)
		case "revoke":
			return s3KeysRevoke(o, rest)
		}
		return usageError("s3-keys create FS_ID NAME | s3-keys list FS_ID | s3-keys revoke FS_ID ACCESS_KEY_ID")
	case "grants":
		switch name, rest := sub("list", "set", "delete"); name {
		case "list":
			return grantsList(o, rest)
		case "set":
			return grantsSet(o, rest)
		case "delete":
			return grantsDelete(o, rest)
		}
		return usageError("grants list FS_ID | grants set FS_ID TYPE PRINCIPAL_ID MODE | grants delete FS_ID GRANT_ID")
	case "webhooks":
		switch name, rest := sub("create", "list", "delete", "rotate-secret", "enable"); name {
		case "create":
			return webhooksCreate(o, rest)
		case "list":
			return webhooksList(o, rest)
		case "delete":
			return webhooksDelete(o, rest)
		case "rotate-secret":
			return webhooksRotateSecret(o, rest)
		case "enable":
			return webhooksEnable(o, rest)
		}
		return usageError("webhooks create | webhooks list | webhooks delete | webhooks rotate-secret | webhooks enable")
	}
	return usageError("COMMAND; run `mountable help`")
}

// simple runs a command without arguments; with --json it writes fn's
// result.
func simple(o *output, args []string, name string, fn func() (any, error)) error {
	if _, err := newFlags(name).parse(args, 0); err != nil {
		return err
	}
	result, err := fn()
	if err != nil || !o.json {
		return err
	}
	return o.emit(result)
}

// messages is where a command's human messages go: stdout, or stderr when
// stdout carries JSON.
func (o *output) messages() io.Writer {
	if o.json {
		return o.stderr
	}
	return o.stdout
}

// takeOverSignals removes the handler the mount engine's packages install at
// init, which exits the process on SIGINT, SIGTERM, SIGHUP or SIGALRM. This
// process decides how a mount ends (see lifecycle.go); other signals keep
// their default behaviour.
func takeOverSignals() {
	signal.Reset(os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGALRM)
}

func printVersion(out io.Writer) {
	fmt.Fprintf(out, "mountable %s\n", version)
}

func printLicenses(out io.Writer) {
	fmt.Fprint(out, mountable.ThirdPartyNotices)
}
