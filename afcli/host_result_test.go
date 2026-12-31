package afcli

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon"
	"gopkg.in/yaml.v3"
)

func resultFixture(v2, alias bool, form int) string {
	header := "machine: {id: fixture}\norchestrator: {url: stub}\ncapacity: {maxConcurrentSessions: 5}\n"
	section := "projects"
	if v2 {
		section = "repositories"
		header += "projectAdmissionVersion: 2\nenabledProjectIds: [a, b]\n"
	}
	var rows []string
	for i, x := range []string{"a", "a2", "b"} {
		p := x[:1]
		source := "x/" + x
		id := "r" + x
		if !v2 {
			id = p
		}
		if form == 11 {
			id = "' " + id + " '"
			p = "' " + p + " '"
		}
		if form == 12 {
			header += "id" + x + ": &id" + x + " " + id + "\n"
			id = "*id" + x
		}
		if form == 13 {
			source = "' " + source + " '"
		}
		identity := "id: " + id + ", repository: " + source
		if v2 {
			identity = "id: " + id + ", projectId: " + p + ", source: " + source
		}
		g := "git: {sshKey: g" + x + "}, note: g" + x
		row := identity + ", " + g
		switch form {
		case 1:
			row += fmt.Sprintf(", primary: %t, pathId: path%s", i == 0, x)
		case 2:
			header += "row" + x + ": &r" + x + " {" + row + "}\n"
			rows = append(rows, "*r"+x)
			continue
		case 3:
			row = identity + fmt.Sprintf(", <<: {primary: %t, %s}", i == 0, g)
		case 4:
			if i == 0 {
				header += "d: &d {nested: {a: [1, 2]}, override: old}\ne: &e {more: {b: 2}}\n"
			}
			row += ", <<: [*d, *e], override: new"
		case 5:
			row = "<<: {" + identity + "}, " + g
		case 6:
			if i == 0 {
				rows = append(rows, "&first {"+row+"}")
				continue
			}
			row = identity + ", <<: *first"
		case 7:
			row = identity + ", git: *g, note: *n"
			if i == 0 {
				row = identity + ", git: &g {sshKey: ga}, note: &n ga"
			}
		case 8:
			if i == 0 {
				header += "helper: &h {kind: ssh, extra: kept}\n"
			}
			row += ", credentialHelper: *h"
		case 9:
			row += ", <<: {credentialHelper: {kind: ssh}}"
		case 10:
			row += ", credentialHelper: {<<: {kind: ssh}}"
		case 14:
			row = identity + ", git: {sshKey: g" + x + ", nested: {data: [a,b]}}, note: {nested: [1,2]}"
		case 15:
			row = identity + ", git: null, credentialHelper: null, note: null"
		case 16:
			row = "'note': g" + x + ", 'git': {'sshKey': g" + x + "}, " + strings.Replace(identity, "id:", "'id':", 1)
		}
		rows = append(rows, "{"+row+"}")
	}
	list := "[" + strings.Join(rows, ", ") + "]"
	if alias {
		header += "list: &list " + list + "\n"
		list = "*list"
	}
	return header + section + ": " + list + "\n"
}

type resultRow struct {
	ID                 string
	Project            string `yaml:"projectId"`
	Source, Repository string
	Primary            bool
	Path               string `yaml:"pathId"`
	Helper             any    `yaml:"credentialHelper"`
	Git, Note          any
	Extra              map[string]any `yaml:",inline"`
}
type resultFile struct {
	Version                int      `yaml:"projectAdmissionVersion"`
	Mode                   string   `yaml:"projectAdmissionMode"`
	IDs                    []string `yaml:"enabledProjectIds"`
	Projects, Repositories []resultRow
	Capacity               map[string]int
}

// Read the two lists independently. A repository wins over its mirror.
func resultMeaning(t *testing.T, data []byte) (resultFile, map[string]resultRow) {
	t.Helper()
	var f resultFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	rows := map[string]resultRow{}
	for _, r := range f.Projects {
		r.Project = strings.TrimSpace(r.ID)
		r.Source = strings.TrimSpace(r.Repository)
		r.Repository = ""
		r.Primary, r.Path = false, ""
		hash := sha256.Sum256([]byte(r.ID + "\x00" + r.Source))
		r.ID = fmt.Sprintf("repo-%x", hash[:6])
		rows[r.Source] = r
		if f.Version == 0 && !slices.Contains(f.IDs, r.Project) {
			f.IDs = append(f.IDs, r.Project)
		}
	}
	for _, r := range f.Repositories {
		r.Project = strings.TrimSpace(r.Project)
		r.ID = strings.TrimSpace(r.ID)
		r.Source = strings.TrimSpace(r.Source)
		rows[r.Source] = r
	}
	f.Projects, f.Repositories = nil, nil
	slices.Sort(f.IDs)
	return f, rows
}

func TestHostResults(t *testing.T) {
	saved, refused := 0, 0
	for _, v2 := range []bool{false, true} {
		for _, alias := range []bool{false, true} {
			for form := 1; form <= 16; form++ {
				seed := resultFixture(v2, alias, form)
				for _, op := range []string{"mode", "allow", "again", "credentials", "remove", "disable", "pause", "noop"} {
					t.Run(fmt.Sprintf("v2=%t/alias=%t/%d/%s", v2, alias, form, op), func(t *testing.T) {
						path := filepath.Join(t.TempDir(), "daemon.yaml")
						if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
							t.Fatal(err)
						}
						cfg, err := afclient.ReadDaemonYAML(path)
						if err != nil {
							t.Fatal(err)
						}
						if _, err = daemon.LoadConfig(path); err != nil {
							t.Fatal(err)
						}
						want, rows := resultMeaning(t, []byte(seed))
						if op != "noop" && op != "pause" {
							want.Version = 2
						}
						switch op {
						case "mode":
							cfg.SetProjectAdmissionMode("all-routed")
							want.Mode = "all-routed"
						case "allow":
							cfg.AddOrUpdateProject(afclient.ProjectEntry{RepoURL: "new"})
							want.IDs = append(want.IDs, "new")
							rows["new"] = resultRow{ID: "repo-22c1e94f29ee", Source: "new", Project: "new"}
						case "again":
							cfg.AddOrUpdateProject(afclient.ProjectEntry{RepoURL: "x/a"})
							r := rows["x/a"]
							r.Helper = nil
							rows["x/a"] = r
						case "credentials":
							cfg.SetRepositoryCredentialHelper("x/a", &afclient.CredentialHelper{Kind: "gh"})
							r := rows["x/a"]
							r.Helper = map[string]any{"kind": "gh"}
							rows["x/a"] = r
						case "remove":
							cfg.RemoveProject("x/a")
							delete(rows, "x/a")
						case "disable":
							cfg.DisableProject("b")
							want.IDs = []string{"a"}
						case "pause":
							want.Capacity["maxConcurrentSessions"] = 0
						}
						if op == "pause" {
							err = afclient.WriteDaemonYAMLWithCapacity(path, cfg, "capacity.maxConcurrentSessions", 0)
						} else {
							err = afclient.WriteDaemonYAML(path, cfg)
						}
						data, readErr := os.ReadFile(path)
						if readErr != nil {
							t.Fatal(readErr)
						}
						if err != nil {
							refused++
							if op == "pause" || op == "noop" || v2 && op == "mode" || !alias && slices.Contains([]int{1, 11, 13, 14, 15, 16}, form) || string(data) != seed || !strings.Contains(err.Error(), "please write this entry out") {
								t.Fatalf("unexpected refusal: %v", err)
							}
						} else {
							saved++
							got, actual := resultMeaning(t, data)
							if !reflect.DeepEqual(want, got) || !reflect.DeepEqual(rows, actual) {
								t.Fatalf("want %+v %+v got %+v %+v\n%s", want, rows, got, actual, data)
							}
						}
						if _, err = daemon.LoadConfig(path); err != nil {
							t.Fatal(err)
						}
						cfg, err = afclient.ReadDaemonYAML(path)
						if err != nil {
							t.Fatal(err)
						}
						if err = afclient.WriteDaemonYAML(path, cfg); err != nil {
							t.Fatal(err)
						}
						again, err := os.ReadFile(path)
						if err != nil || !bytes.Equal(data, again) {
							t.Fatalf("second save: %v %s", err, again)
						}
					})
				}
			}
		}
	}
	t.Logf("%d saved, %d refused", saved, refused)
	if saved != 246 || refused != 266 {
		t.Fail()
	}
}

func TestHostEdges(t *testing.T) {
	const v2 = "projectAdmissionVersion: 2\n"
	const consent = "projectAdmissionMode: all-routed\n"
	const cap5 = "capacity: {maxConcurrentSessions: 5}"
	const cap0 = "maxConcurrentSessions: 0"
	const z = "projects: [{id: z, repository: x/z, git: {sshKey: gz}, note: kept}]\n"
	const both = "repositories: [{id: rz, projectId: z, source: x/z, git: {sshKey: effective}}]\n"
	for _, tc := range []struct{ name, seed, op, want, refuse string }{
		{"move", v2 + "enabledProjectIds: [a]\nrepositories: [{id: ra, projectId: a, source: x/a}, {id: rb, projectId: b, source: x/b}]\nprojects: [{id: a, repository: x/a}, {id: z, repository: x/z, git: {sshKey: gz}, note: kept}]\n", "enable", "sshKey: gz", ""},
		{"inherit", "d: &d {projectAdmissionMode: all-routed}\n<<: *d\n" + v2 + consent, "withdraw", "", "projectAdmissionMode"},
		{"append", "note: |\n  kept", "pause", "", "newline"},
		{"existing", cap5, "pause", cap0, ""},
		{"cr", "note: kept\r" + cap5 + "\r", "pause", "", "line ending"},
		{"nel", "note: kept\u0085" + cap5 + "\n", "pause", "", "line ending"},
		{"ls", "note: kept\u2028" + cap5 + "\n", "pause", "", "line ending"},
		{"ps", "note: kept\u2029" + cap5 + "\n", "pause", "", "line ending"},
		{"crlf", "note: kept\r\n" + cap5 + "\r\n", "pause", cap0, ""},
		{"bom", "\ufeff" + cap5 + "\n", "pause", "\ufeffcapacity", ""},
		{"bomOnly", "\ufeff", "allow", "source: new", ""},
		{"empty", "", "allow", "source: new", ""},
		{"missing", "", "allow", "source: new", ""},
		{"removeBoth", v2 + both + z, "remove", "projects: []", ""},
		{"removeOnly", v2 + z, "remove", "projects: []", ""},
		{"winner", v2 + "enabledProjectIds: [z]\n" + both + z, "disable", "sshKey: effective", ""},
		{"spaces", v2 + "enabledProjectIds: [' a ']\nrepositories: [{id: ' ra ', projectId: ' a ', source: x/a}]\n", "spaces", "' ra '", ""},
		{"broken", "localRuntime: {executionSecurity: {wrong: true}}\n" + cap5 + "\n", "pause", cap0, ""},
		{"below", cap5 + "\nmachine: wrong\n", "pause", cap0, ""},
		{"local", "machine: {id: fixture}\norchestrator: {url: 'file:///queue'}\nlocalRuntime: {}\n", "allow", "source: new", ""},
		{"chomp", v2 + "note: |+\n  kept\n" + consent + "\n", "withdraw", "", "note"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			if tc.name != "missing" {
				if err := os.WriteFile(path, []byte(tc.seed), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := afclient.ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.op {
			case "enable":
				cfg.EnableProject("b")
			case "withdraw":
				cfg.SetProjectAdmissionMode("enumerated")
			case "disable":
				cfg.DisableProject("z")
			case "remove":
				if !cfg.RemoveProject("x/z") {
					t.Fatal("missing resource")
				}
			case "spaces":
				if !cfg.IsProjectEnabled(" a ") || cfg.FindRepository("x/a") < 0 {
					t.Fatal("lookup")
				}
				cfg.DisableProject(" a ")
				if err = afclient.WriteDaemonYAML(path, cfg); err != nil {
					t.Fatal(err)
				}
				cfg, err = afclient.ReadDaemonYAML(path)
				if err != nil {
					t.Fatal(err)
				}
				if cfg.IsProjectEnabled("a") {
					t.Fatal("disable")
				}
				cfg.EnableProject(" a ")
				if !cfg.IsProjectEnabled("a") {
					t.Fatal("enable")
				}
			}
			switch tc.op {
			case "pause":
				err = afclient.WriteDaemonYAMLWithCapacity(path, cfg, "capacity.maxConcurrentSessions", 0)
			case "allow":
				_, err = newTestProjectCmd(&fileConfigRW{path: path}, "", []string{"allow", "new", "--no-credentials"})
			default:
				err = afclient.WriteDaemonYAML(path, cfg)
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.refuse != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refuse) || !strings.Contains(err.Error(), "please write this entry out") || string(data) != tc.seed {
					t.Fatalf("expected unchanged refusal for %s, got %v", tc.refuse, err)
				}
				return
			}
			if err != nil || !bytes.Contains(data, []byte(tc.want)) {
				t.Fatalf("save: %v %s", err, data)
			}
			cfg, err = afclient.ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.op {
			case "pause":
				if cfg.Capacity.MaxConcurrentSessions != 0 {
					t.Fatal("not paused")
				}
			case "enable":
				if !cfg.IsProjectEnabled("b") || cfg.FindRepository("x/z") < 0 || !bytes.Contains(data, []byte("note: kept")) || len(cfg.Projects) != 2 {
					t.Fatalf("lost resource: %s", data)
				}
			case "remove":
				if bytes.Contains(data, []byte("x/z")) {
					t.Fatalf("resource remains: %s", data)
				}
			case "disable":
				if cfg.IsProjectEnabled("z") || bytes.Contains(data, []byte("sshKey: gz")) {
					t.Fatalf("stale mirror: %s", data)
				}
			case "spaces":
				if !cfg.IsProjectEnabled(" a ") || cfg.FindProject("x/a") < 0 {
					t.Fatal("missing enabled project")
				}
			case "allow":
				if !cfg.IsProjectEnabled("new") {
					t.Fatal("missing admission")
				}
			}
		})
	}
}

func TestHostSaveCases(t *testing.T) {
	const header = "machine: {id: fixture}\norchestrator: {url: stub}\n"
	const v2 = "projectAdmissionVersion: 2\n"
	const shared = "repositories: [{id: r1, projectId: a, source: x/r, git: {sshKey: ga}}, {id: r2, projectId: b, source: x/r}]\nprojects: [{id: b, repository: x/r, git: {sshKey: gb}}]\n"
	const one = v2 + "enabledProjectIds: [b]\n" + shared
	const good = "  - {id: a, repository: x/a}\n"
	const typo = header + v2 + "projectAdmissionMode: all_routed\n"
	for _, tc := range []struct{ name, seed, op, want string }{
		{"empty", v2 + "enabledProjectIds: # mine\n  - a\nprojects: # rows\n" + good, "remove", "enabledProjectIds: [] # mine\nprojects: [] # rows\n"},
		{"stillEmpty", "enabledProjectIds: # mine\n  []\n", "upgrade", "enabledProjectIds: [] # mine"},
		{"enable", one, "enable", ""},
		{"allow", one, "x/r", ""},
		{"other", v2 + "enabledProjectIds: [a, b]\n" + shared, "new", ""},
		{"many", "capacity: {maxConcurrentSessions: 3, maxConcurrentScans: many}\n", "pause", "maxConcurrentScans: many"},
		{"quoted", "capacity: {maxConcurrentSessions: 3, maxConcurrentScans: \"4\"}\n", "pause", "maxConcurrentScans: \"4\""},
		{"cores", "capacity: {maxConcurrentSessions: 3, maxVCpuPerSession: 2 cores}\n", "pause", "maxVCpuPerSession: 2 cores"},
		{"null", header + "projects:\n  -\n" + good, "pause", "projects:\n  -\n" + good},
		{"git", "projects: [{id: a, repository: x/a, git: nonsense}]\n", "pause", "git: nonsense"},
		{"version", "projectAdmissionVersion: 1\nprojects:\n" + good, "pause", "projectAdmissionVersion: 1"},
		{"mode", typo, "mode", ""},
		{"duplicate", "projects:\n" + good + good, "reject", "delete one of the two rows"},
		{"ambiguous", v2 + "repositories: [{id: rc, projectId: c, source: x/private}]\nprojects:\n  - {id: a, repository: x/private}\n  - {id: b, repository: x/private}\n", "reject", "projects: ambiguous repository at line 5"},
		{"end", "note: kept\n...\n", "reject", "ends with ..."},
		{"indent", "  note: kept\n", "reject", "top-level keys are indented"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			if err := os.WriteFile(path, []byte(tc.seed), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := afclient.ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			rw := &fileConfigRW{path: path}
			switch tc.op {
			case "remove":
				if !cfg.RemoveProject("x/a") {
					t.Fatal("missing resource")
				}
				err = afclient.WriteDaemonYAML(path, cfg)
			case "enable":
				cfg.EnableProject("a")
				err = afclient.WriteDaemonYAML(path, cfg)
			case "upgrade":
				cfg.SetProjectAdmissionMode("enumerated")
				err = afclient.WriteDaemonYAML(path, cfg)
			case "x/r", "new":
				_, err = newTestProjectCmd(rw, "", []string{"allow", tc.op, "--no-credentials"})
			case "mode":
				if err = afclient.WriteDaemonYAML(path, cfg); err != nil {
					t.Fatal(err)
				}
				if err = afclient.WriteDaemonYAMLWithCapacity(path, cfg, "capacity.maxConcurrentSessions", 0); err != nil {
					t.Fatal(err)
				}
				if data, e := os.ReadFile(path); e != nil || !bytes.HasPrefix(data, []byte(typo)) {
					t.Fatal("unrequested mode change")
				}
				_, err = newTestProjectCmd(rw, "", []string{"mode", "enumerated"})
			case "reject":
				cfg.EnableProject("c")
				err = afclient.WriteDaemonYAML(path, cfg)
			case "pause":
				err = afclient.WriteDaemonYAMLWithCapacity(path, cfg, "capacity.maxConcurrentSessions", 0)
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.op == "reject" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "x/private") || string(data) != tc.seed {
					t.Fatalf("expected unchanged refusal with %q, got %v", tc.want, err)
				}
				return
			}
			if err != nil || !bytes.Contains(data, []byte(tc.want)) {
				t.Fatalf("save: %v %s", err, data)
			}
			cfg, err = afclient.ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			switch tc.op {
			case "pause":
				if !bytes.Contains(data, []byte("maxConcurrentSessions: 0")) || cfg.Capacity.MaxConcurrentSessions != 0 {
					t.Fatal("not paused")
				}
			case "mode":
				if cfg.ProjectAdmissionMode != "" {
					t.Fatal("mode not repaired")
				}
			case "remove", "upgrade":
				if len(cfg.EnabledProjectIDs)+len(cfg.Repositories) != 0 {
					t.Fatal("resource remains")
				}
			default:
				var f resultFile
				if err := yaml.Unmarshal(data, &f); err != nil {
					t.Fatal(err)
				}
				keys := map[string]any{}
				for _, p := range f.Projects {
					keys[p.ID] = p.Git
				}
				if !cfg.IsProjectEnabled("a") || !cfg.IsProjectEnabled("b") ||
					!reflect.DeepEqual(keys["a"], map[string]any{"sshKey": "ga"}) || !reflect.DeepEqual(keys["b"], map[string]any{"sshKey": "gb"}) || tc.op == "new" && !cfg.IsProjectEnabled("new") {
					t.Fatalf("wrong rows: %s", data)
				}
			}
			if tc.name == "null" || tc.name == "mode" {
				if _, err := daemon.LoadConfig(path); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
