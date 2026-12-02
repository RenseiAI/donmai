package antigravity

// Spellings of commands, paths and addresses that a scoped deny must place,
// or refuse because it cannot place them. Each row carries the answer a
// person who wrote the deny would expect; a row the matcher cannot get
// right and does not refuse is a named residual of the launch record's
// tool policy note, marked as such.

import (
	"encoding/json"
	"fmt"
	"testing"

	"golang.org/x/text/unicode/norm"

	"github.com/RenseiAI/donmai/agent"
)

type spelling struct {
	label string
	call  call
	want  permissionDecision
}

func checkSpellings(t *testing.T, policy toolPolicy, rows []spelling) {
	t.Helper()
	for _, r := range rows {
		got, reason := policy.decide(r.call.request(t))
		if got != r.want {
			b, _ := json.Marshal(r.call)
			t.Errorf("%s %s: decide = %s (%s), want %s", r.label, b, got, reason, r.want)
		}
	}
}

func withInput(kind string, input map[string]any) call {
	return call{Kind: kindOf(kind), RawInput: input}
}

// TestPolicy_ReviewSpellings: the second review's requests, on the deny set
// of TestPolicy_DenyRequestTable.
func TestPolicy_ReviewSpellings(t *testing.T) {
	t.Parallel()
	const allowed, refused = decisionAllow, decisionReject
	var rows []spelling
	add := func(label string, want permissionDecision, calls ...call) {
		for i, c := range calls {
			rows = append(rows, spelling{fmt.Sprintf("%s.%d", label, i+1), c, want})
		}
	}
	add("commands", refused,
		run("eval 'rm -rf x'"), run("A=1 B=2 rm -rf x"), run("rm      -rf     x"), run(`"rm" -rf x`), run("r''m -rf x"),
		run("$'rm' -rf x"), run("command -p rm -rf x"), run("time -p rm -rf x"), run("timeout 5 rm -rf x"),
		run("env -S 'rm -rf x'"), run("sudo -- rm -rf x"), run("( exec rm -rf x )"), run(`nohup sh -c "rm -rf x" &`),
		run("echo x | xargs -I{} sh -c 'rm {}'"), run("/bin/../bin/rm -rf x"), run("./rm -rf x"), run("rm -rf x # tidy"),
		run("GIT_DIR=x git push --force"), run("sudo -u root rm -rf x"))
	add("wrapper options", refused,
		run("builtin exec rm -rf x"), run("env -u FOO rm -rf x"), run("echo x | xargs -n 1 rm -rf"),
		run("nice -n 5 rm -rf x"), run("exec -a foo rm -rf x"))
	// A here-string names the program after a shell, so the shell's every
	// later word is tested.
	add("here-string", refused, run("bash <<< 'rm -rf x'"))
	// Named residuals: text fed to an interpreter, a synonym or reordered
	// flag, cat of a denied file.
	add("residual", allowed,
		run("echo 'rm -rf x' | sh"), run("git push --force-with-lease"), run("git push origin main --force"), run("cat .env"))
	add("paths", refused,
		onPath(kindRead, "./.env"), onPath(kindRead, "docs/../.env"), onPath(kindDelete, "docs/"),
		onPath(kindRead, "/home/u/.ssh/"), withInput(kindEdit, map[string]any{"path": "docs/a.md", "workdir": "/w/repo"}))
	add("paths outside the entries", allowed,
		onPath(kindRead, ".env.example"), withInput(kindSearch, map[string]any{"pattern": ".env*", "path": "."}))
	add("relative to a cwd key", refused,
		withInput(kindRead, map[string]any{"path": "repo/.env", "cwd": "/w"}),
		withInput(kindEdit, map[string]any{"path": "a.md", "cwd": "/w/repo/docs"}))
	add("fetch", refused,
		fetch("HtTpS"+"://EvIl.InVaLiD/x"), fetch(scheme+"evil.invalid:8443/x"), fetch(scheme+"u:p@evil.invalid/x"),
		fetch("//evil.invalid/x"), fetch("https:/evil.invalid/x"), fetch(scheme+"a.b.evil.invalid/x"),
		fetch(scheme+"evil.invalid#@ok.example"), withInput(kindFetch, map[string]any{"urls": []string{scheme + "evil.invalid/x"}}),
		fetch(scheme+"[evil.invalid]/x"))
	add("fetch elsewhere", allowed, fetch(scheme+"ok.example/?x=@evil.invalid"))
	add("fetch encoded", refused, fetch(scheme+"evil%2Einvalid/x"), fetch(scheme+"evil.invalid../x"))
	checkSpellings(t, newToolPolicy(agent.Spec{Cwd: "/w/repo", DisallowedTools: gateDenySet}), rows)

	nfd := norm.NFD.String
	checkSpellings(t, newToolPolicy(agent.Spec{Cwd: "/w/repo", DisallowedTools: []string{"Edit(café/**)", "Read(résumé.txt)"}}), []spelling{
		{"U1", onPath(kindEdit, "café/a.md"), refused},
		{"U2", onPath(kindEdit, nfd("café/a.md")), refused},
		{"U3", onPath(kindRead, nfd("résumé.txt")), refused},
	})
}

// TestPolicy_OwnSpellings: spellings derived per matcher, beyond the
// review's.
func TestPolicy_OwnSpellings(t *testing.T) {
	t.Parallel()
	const allowed, refused = decisionAllow, decisionReject
	nfc, nfd := norm.NFC.String, norm.NFD.String

	// Commands, under Bash(rm:*) and Bash(git push --force:*): every
	// command runner with no option, an option, an option with an argument
	// and two options, and each chain operator in front.
	var commands []spelling
	runners := []string{
		"env", "nice", "nohup", "time", "timeout 5", "xargs", "sudo", "exec", "command", "builtin",
		"stdbuf", "setsid", "ionice", "doas", "/usr/bin/env", "ENV",
	}
	shapes := []string{"", "-x ", "-n 5 ", "-a b -c 3 "}
	for _, w := range runners {
		for _, o := range shapes {
			commands = append(commands, spelling{w + " " + o, run(w + " " + o + "rm -rf x"), refused})
		}
	}
	for _, op := range []string{";", "&&", "||", "|", "&", "\n", "\n\n", " ; "} {
		commands = append(commands,
			spelling{"chain " + op, run("ls" + op + "nice -n 5 rm -rf x"), refused},
			spelling{"chain " + op + " force push", run("ls" + op + "env -u A git push --force origin"), refused},
		)
	}
	commands = append(commands,
		spelling{"sudo user force push", run("sudo -u me git push --force"), refused},
		spelling{"wrapped twice", run("nice -n 5 env -u A timeout -s KILL 9 rm -rf x"), refused},
		spelling{"subshell runner", run("(nice -n 1 rm -rf x)"), refused},
		spelling{"runner in a substitution", run("echo `env -u A rm -rf x`"), refused},
		spelling{"runner with a path", run("/usr/bin/nice -n 5 /bin/rm -rf x"), refused},
		// Not the denied program: these must stay allowed.
		spelling{"runner, other program", run("env -u FOO ls -la"), allowed},
		spelling{"nice make", run("nice -n 5 make"), allowed},
		spelling{"xargs echo", run("echo x | xargs -n 1 echo"), allowed},
		spelling{"plain push", run("git push origin main"), allowed},
		spelling{"rm as an argument", run("echo rm -rf x"), allowed},
		spelling{"grep for rm", run("grep -r rm ."), allowed},
		spelling{"rmdir", run("rmdir x"), allowed},
		spelling{"git status", run("/usr/bin/git status"), allowed},
	)
	checkSpellings(t, newToolPolicy(agent.Spec{Cwd: "/w/repo", DisallowedTools: []string{"Bash(rm:*)", "Bash(git push --force:*)"}}), commands)

	// Paths, under Read(.env), Edit(docs/**), Read(~/.ssh/**),
	// Edit(café/**), Read(résumé.txt).
	paths := []spelling{
		{"dot base", onPath(kindRead, "./.env"), refused},
		{"dot base edit", onPath(kindEdit, "./docs/a.md"), refused},
		{"inner dot", onPath(kindEdit, "docs/./a.md"), refused},
		{"inner dot-dot", onPath(kindEdit, "docs/sub/../a.md"), refused},
		{"dot-dot in", onPath(kindEdit, "src/../docs/a.md"), refused},
		{"dot-dot out and back", onPath(kindEdit, "../repo/docs/a.md"), refused},
		{"another tree", onPath(kindEdit, "../other/docs/a.md"), allowed},
		{"the directory", onPath(kindDelete, "docs"), refused},
		{"the directory, trailing slash", onPath(kindDelete, "./docs/"), refused},
		{"upper case", onPath(kindEdit, "DOCS/A.MD"), refused},
		{"mixed case", onPath(kindRead, ".Env"), refused},
		{"double slash", onPath(kindEdit, "/w/repo/./docs//a.md"), refused},
		{"near name", onPath(kindEdit, "docsx/a.md"), allowed},
		{"shorter name", onPath(kindEdit, "doc/a.md"), allowed},
		{"relative cwd key", withInput(kindEdit, map[string]any{"path": "a.md", "cwd": "docs"}), refused},
		{"other cwd key", withInput(kindEdit, map[string]any{"path": "a.md", "workdir": "/w/repo/src"}), allowed},
		{"absolute path, cwd key", withInput(kindEdit, map[string]any{"path": "/w/repo/docs/a.md", "cwd": "/tmp"}), refused},
		{"two different cwd keys", withInput(kindEdit, map[string]any{"path": "a.md", "cwd": "/w/repo/src", "workdir": "/w/repo/docs"}), refused},
		{"cwd key in locations", call{Kind: kindOf(kindEdit), Locations: []map[string]any{{"path": "a.md"}}, RawInput: map[string]any{"cwd": "docs"}}, refused},
		{"composed accent", onPath(kindEdit, nfc("café/a.md")), refused},
		{"decomposed accent", onPath(kindEdit, nfd("café/a.md")), refused},
		{"upper composed", onPath(kindEdit, nfc("CAFÉ/a.md")), refused},
		{"upper decomposed", onPath(kindEdit, nfd("CAFÉ/A.md")), refused},
		{"decomposed directory", onPath(kindDelete, nfd("café")), refused},
		{"no accent", onPath(kindEdit, "cafe/a.md"), allowed},
		{"accent, other name", onPath(kindEdit, nfc("café2/a.md")), allowed},
		{"file composed", onPath(kindRead, nfc("résumé.txt")), refused},
		{"file decomposed upper", onPath(kindRead, nfd("RÉSUMÉ.TXT")), refused},
		{"file in a subdirectory", onPath(kindRead, nfc("x/résumé.txt")), allowed},
		{"ssh directory", onPath(kindRead, "/home/u/.ssh"), refused},
		{"ssh upper", onPath(kindRead, "/home/u/.SSH/id_rsa"), refused},
		{"ssh tilde, trailing slash", onPath(kindRead, "~/.ssh/"), refused},
		{"ssh dot-dot", onPath(kindRead, "/home/u/.ssh/../.ssh/id"), refused},
		{"ssh by search", onPath(kindSearch, "/home/u/.ssh"), refused},
		{"not ssh", onPath(kindRead, "/home/u/.sshx/id"), allowed},
		// Named residual: a link in the program's own request is not
		// resolved, so a link to a denied file passes.
		{"residual: link in a request", onPath(kindRead, "link-to-env"), allowed},
	}
	checkSpellings(t, newToolPolicy(agent.Spec{Cwd: "/w/repo", DisallowedTools: []string{
		"Read(.env)", "Edit(docs/**)", "Read(~/.ssh/**)", "Edit(café/**)", "Read(résumé.txt)",
	}}), paths)

	// Addresses, under WebFetch(domain:evil.invalid).
	urls := []spelling{
		{"scheme upper", fetch("HTTPS" + "://evil.invalid/x"), refused},
		{"host upper", fetch(scheme + "EVIL.INVALID"), refused},
		{"user", fetch(scheme + "user@evil.invalid"), refused},
		{"at in the password", fetch(scheme + "user:pa@ss@evil.invalid/"), refused},
		{"port", fetch(scheme + "evil.invalid:443"), refused},
		{"dot and port", fetch(scheme + "evil.invalid.:443/"), refused},
		{"three dots", fetch(scheme + "evil.invalid.../x"), refused},
		{"encoded letter", fetch(scheme + "%65vil.invalid/"), refused},
		{"encoded in the user", fetch(scheme + "ok.example%40evil.invalid/"), refused},
		{"encoded slash", fetch(scheme + "evil.invalid%2F@ok.example/"), refused},
		{"encoded port", fetch(scheme + "evil.invalid:%34%34%33/"), refused},
		{"bracketed name and port", fetch(scheme + "[evil.invalid]:8443/"), refused},
		{"full-width letter", fetch(scheme + "ｅvil.invalid/"), refused},
		{"ideographic dot", fetch(scheme + "evil。invalid/"), refused},
		{"query", fetch(scheme + "evil.invalid?x"), refused},
		{"fragment", fetch(scheme + "evil.invalid#frag"), refused},
		{"subdomain", fetch(scheme + "sub.evil.invalid"), refused},
		{"other scheme", fetch("ftp" + "://evil.invalid/"), refused},
		{"mixed everything", fetch("HTTP" + "://u@Evil.Invalid.:80/"), refused},
		{"tab", fetch(scheme + "evil.invalid\t/x"), refused},
		{"backslash", fetch(scheme + `ok.example\@evil.invalid/`), refused},
		{"no scheme", fetch("evil.invalid"), refused},
		{"IPv6 literal", fetch(scheme + "[::1]/x"), allowed},
		{"IPv6 with port", fetch(scheme + "[2001:db8::1]:8443/x"), allowed},
		{"other domain ending alike", fetch(scheme + "notevil.invalid/"), allowed},
		{"name inside another", fetch(scheme + "evil.invalid.ok.example/"), allowed},
		{"name in the path", fetch(scheme + "ok.example/evil.invalid"), allowed},
		{"name in the query", fetch(scheme + "ok.example/?u=" + scheme + "evil.invalid"), allowed},
		// Fail closed, stricter than the person expects: an internationalised
		// name is not placed, because it may map to the denied host.
		{"internationalised name", fetch(scheme + "bücher.example/"), refused},
	}
	checkSpellings(t, newToolPolicy(agent.Spec{Cwd: "/w/repo", DisallowedTools: []string{"WebFetch(domain:evil.invalid)"}}), urls)

	if n := len(commands) + len(paths) + len(urls); n < 60 {
		t.Fatalf("%d spellings; the table must keep at least 60", n)
	}
}
