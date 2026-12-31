package daemon

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/ptyhost"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

const moveSeed = `
export HOME="$T" GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL="$T/.gitconfig"
git config --global user.name Test
git config --global user.email test@example.org
git config --global protocol.file.allow always
git config --global init.defaultBranch main
git init -q --bare "$T/repo.git"
git -C "$T/repo.git" config uploadpack.allowFilter true
git -C "$T/repo.git" config uploadpack.allowAnySHA1InWant true
git init -q --bare "$T/lib.git"
git clone -q "$T/lib.git" "$T/lib0"
(cd "$T/lib0"; echo lib>lib.txt; git add .; git commit -qm lib; git push -q origin HEAD:main)
git clone -q "$T/repo.git" "$T/seed"
cd "$T/seed"
mkdir dir; echo a>a.txt; echo b>dir/b.txt; echo c>dir/c.txt; printf '#!/bin/sh\n'>run.sh; chmod +x run.sh; echo ign>.gitignore
git add .; git commit -qm one; echo a2>a.txt; git commit -qam two; git push -q origin HEAD:main
`

func TestMoveWorkFolder(t *testing.T) {
	t.Parallel()
	const (
		clone    = "git clone -q $T/repo.git $W; cd $W; git checkout -q -b topic; "
		mainRepo = "git clone -q $T/repo.git $T/real; cd $T/real; "
		realRepo = mainRepo + "git checkout -q -b topic; "
		sub      = clone + "git submodule --quiet add $T/lib.git sub; git commit -qm sub; "
		other    = clone + "git checkout -q -b o main; echo o>a.txt; git commit -qam o; "
		back     = "git push -q origin o; git checkout -q topic; echo z>a.txt; git commit -qam z; "
		conflict = other + back + "git merge -q o || true; "
		resolve  = "echo zz>a.txt; git add a.txt"
		advance  = "(cd sub; echo d>>lib.txt; git commit -qam adv); "
		partial  = "git clone -q --filter=blob:none --sparse file://$T/repo.git $W; cd $W; git sparse-checkout set dir; git checkout -q -b topic; "
		shallow  = "git clone -q --depth 1 file://$T/repo.git $W; cd $W; git checkout -q -b topic; echo n>new.txt; "
		outside  = "mkdir $T/out; echo secret>$T/out/b.txt; echo c>$T/out/c.txt; rm -r dir; ln -s $T/out dir"
		linked   = "git worktree add -q -b topic $W; cd $W; "
		move     = ""
		refuse   = "!"
	)
	fold := move
	if runtime.GOOS == "darwin" {
		fold = refuse
	}
	for _, tc := range []struct{ name, setup, want string }{
		{"case-mv-file", clone + `mv a.txt A.txt`, fold},
		{"case-mv-file-edited", clone + `mv a.txt A.txt; echo x>>A.txt`, fold},
		{"case-mv-dir", clone + `mv dir Dir`, fold},
		{"case-mv-dir-newfile", clone + `mv dir Dir; echo n>Dir/n.txt`, fold},
		{"nfd-name", clone + `printf n>$'e\xcc\x81'`, fold},
		{"nfc-to-nfd", clone + `printf n>$'\xc3\xa9'; git add .; git commit -qm n; mv $'\xc3\xa9' $'e\xcc\x81'`, fold},
		{"sub-inner-staged-pointer", `git init -q --bare $T/mid.git; git clone -q $T/mid.git $T/m0; cd $T/m0; git submodule --quiet add $T/lib.git in; git commit -qm m; git push -q origin HEAD:main; git clone -q $T/repo.git $W; cd $W; git checkout -q -b topic; git submodule --quiet add $T/mid.git sub; git submodule --quiet update --init --recursive; git commit -qm sub; (cd sub/in; echo q>>lib.txt; git commit -qam q; git push -q origin HEAD:refs/heads/q; git fetch -q); git -C sub add in`, refuse},
		{"sub-staged-pointer-pushed", sub + `(cd sub; echo q>>lib.txt; git commit -qam q; git push -q origin HEAD:q); git add sub`, refuse},
		{"sub-added-uncommitted", clone + `git submodule --quiet add $T/lib.git sub`, refuse},
		{"sub-empty-dir-kept", sub + `git submodule --quiet deinit -f sub`, "sub"},
		{"intent-to-add", clone + `echo n>n; git add -N n`, move},
		{"staged-then-edited", clone + `echo n>n; git add n; echo m>>n; echo x>a.txt; git add a.txt; echo y>a.txt`, move},
		{"staged-then-deleted", clone + `echo n>n; git add n; rm n`, move},
		{"staged-delete-file-kept", clone + `git rm -q --cached a.txt`, move},
		{"staged-mode-only", clone + `git update-index --chmod=+x a.txt`, move},
		{"filemode-false", clone + `git config core.fileMode false; chmod +x a.txt; echo x>>a.txt`, refuse},
		{"filemode-false-newfile", clone + `git config core.fileMode false; printf '#!/bin/sh\n'>new.sh; chmod +x new.sh`, move},
		{"symlinks-false", clone + `ln -s a.txt l; git add l; git commit -qm l; git push -q origin HEAD; git config core.symlinks false; rm l; printf dir>l`, refuse},
		{"notes", clone + `git notes add -m hello`, refuse},
		{"refs-original", clone + `git update-ref refs/original/refs/heads/topic HEAD~1`, refuse},
		{"custom-ref-only-commit", clone + `echo o>o; git add o; git commit -qm o; git update-ref refs/keep/one HEAD; git reset -q --hard HEAD~1`, refuse},
		{"worktree-ref", clone + `git update-ref refs/worktree/w HEAD~1`, refuse},
		{"grafts", clone + `git rev-parse HEAD > .git/info/grafts; echo n>n`, refuse},
		{"info-attributes", clone + `echo '*.txt eol=crlf'>.git/info/attributes; echo n>n.txt`, move},
		{"info-attributes-crlf-file", clone + `echo '*.txt text eol=crlf'>.git/info/attributes; printf 'n\r\n'>n.txt`, move},
		{"global-excludes", clone + `echo glo > $T/gi; git config core.excludesFile $T/gi; echo n>glo`, "glo"},
		{"encoding-attr", clone + `echo '*.u16 working-tree-encoding=UTF-16LE'>.gitattributes; printf 'a\0b\0'>f.u16`, move},
		{"text-auto-lf", clone + `echo '* text=auto'>.gitattributes; printf 'x\ny\n'>n.txt`, move},
		{"text-auto-crlf", clone + `echo '* text=auto'>.gitattributes; printf 'x\r\ny\r\n'>n.txt`, refuse},
		{"lfs-pointer-smudged", clone + `echo '*.bin filter=lfs diff=lfs merge=lfs -text'>.gitattributes; git config filter.lfs.clean 'sed s/raw/ptr/'; git config filter.lfs.smudge 'sed s/ptr/raw/'; echo raw>x.bin; git add .; git commit -qm lfs`, refuse},
		{"nested-dirs-empty", clone + `mkdir -p e1/e2/e3`, "e1/e2/e3"},
		{"dir-only-ignored", clone + `mkdir d3; echo n>d3/ign`, "d3/ign"},
		{"setgid-private-mode", clone + `echo n>n; chmod 600 n; chmod 700 dir`, move},
		{"hardlink", clone + `ln a.txt h.txt`, move},
		{"self-loop-link", clone + `ln -s l l; ln -s . here`, move},
		{"rerere", clone + `git config rerere.enabled true; mkdir -p .git/rr-cache/abc; echo x>.git/rr-cache/abc/preimage; echo n>n`, move},
		{"unknown-git-state", clone + `echo hi>.git/JJ_STATE; echo n>n`, refuse},
		{"git-dir-user-file", clone + `mkdir .git/my-notes; echo hi>.git/my-notes/a; echo n>n`, refuse},
		{"custom-hook", clone + `printf '#!/bin/sh\n'>.git/hooks/pre-commit; chmod +x .git/hooks/pre-commit; echo n>n`, move},
		{"sparse-dirty-outside", clone + `git sparse-checkout set dir; mkdir -p z; echo n>z/new.txt`, move},
		{"sparse-nocone", clone + `git sparse-checkout set --no-cone '/dir/' ; echo n>dir/new.txt`, move},
		{"head-other-worktree", `git clone -q $T/repo.git $T/real; cd $T/real; git worktree add -q -b topic $W; git worktree add -q -b t2 $T/w2; echo z>$T/w2/z; cd $W; echo n>n`, move},
		{"fsmonitor-index", clone + `git config core.untrackedCache true; git status -s >/dev/null; echo n>n`, move},
		{"backslash-and-dots", clone + `printf n>'a\b'; printf n>'...'; printf n>'.gitx'; mkdir 'sp ace '; printf n>'sp ace /x '`, move},
		{"dotgit-in-ignored-only", clone + `mkdir ign; git clone -q $T/lib.git ign/dep; echo n>n`, "ign/dep"},
		{"big-file", clone + `head -c 5000000 /dev/zero >big.bin`, move},
		{"untracked-gitattributes-binary", clone + `printf '\0\1\r\n\r'>bin; echo '* text=auto'>.gitattributes`, move},
		{"reflog-only-commit", clone + `echo o>o; git add o; git commit -qm o; git reset -q --hard HEAD~1`, move},
		{"linked-common-lock", `git clone -q $T/repo.git $T/real; git -C $T/real worktree add -q -b topic $W; touch $T/real/.git/config.lock`, refuse},
		{"dangling-grafts", clone + `ln -s missing .git/info/grafts`, refuse},
		{"empty-and-link", clone + `mkdir empty; ln -s empty link`, "empty"},
		{"control-dirty", clone + "echo x>>a.txt; echo n>new.txt; echo s>st.txt; git add st.txt; rm dir/b.txt", move},
		{"root-symlink", realRepo + "echo n>new.txt; ln -s $T/real $W", move},
		{"root-symlink-parent-of-repo", "mkdir $T/real; git clone -q $T/repo.git $T/real/r; cd $T/real/r; git checkout -q -b topic; echo n>new.txt; ln -s $T/real $W", move},
		{"root-below-repo-top", realRepo + "echo n>dir/new.txt; echo $T/real/dir >$T/root", refuse},
		{"root-empty-dotgit-inside-outer", realRepo + "mkdir -p dir/w/.git; echo n>dir/w/new.txt; echo $T/real/dir/w >$T/root", refuse},
		{"root-no-repo-files", "mkdir $W; echo n>$W/n.txt", "n.txt"},
		{"root-link-to-repo-inside", realRepo + "echo n>new.txt; mkdir $W; ln -s $T/real $W/r", "r"},
		{"root-bare-inside", "mkdir $W; git clone -q --bare $T/repo.git $W/b.git", "*"},
		{"core-worktree-elsewhere", clone + "mkdir $T/else; cp -R a.txt dir run.sh .gitignore $T/else; echo n>$T/else/new.txt; git config core.worktree $T/else", refuse},
		{"dotgit-symlink", clone + "mv .git $T/gd; ln -s $T/gd .git; echo n>new.txt", move},
		{"separate-git-dir", "git clone -q --separate-git-dir=$T/gd $T/repo.git $W; cd $W; git checkout -q -b topic; echo n>new.txt", move},
		{"linked-worktree", mainRepo + linked + "echo n>new.txt; echo s>s; git add s", move},
		{"unborn-head", "git init -q $W; cd $W; git remote add origin $T/repo.git; echo n>new.txt", refuse},
		{"detached", clone + "git checkout -q --detach; echo n>new.txt", refuse},
		{"no-remote", clone + "git remote remove origin; echo n>new.txt", refuse},
		{"unpushed-commit", clone + "echo n>n; git add n; git commit -qm n", move},
		{"other-branch-unpushed", clone + "git checkout -q -b other; echo o>o; git add o; git commit -qm o; git checkout -q topic", refuse},
		{"stash", clone + "echo x>>a.txt; git stash -q", refuse},
		{"stash-untracked", clone + "echo x>u; git stash -q -u", refuse},
		{"local-tag-unpushed", clone + "echo o>o; git add o; git commit -qm o; git tag keep; git checkout -q topic~1; git branch -f topic HEAD; git checkout -q topic", refuse},
		{"merge-clean-uncommitted", clone + "git checkout -q -b o main; echo o>o; git add o; git commit -qm o; git push -q origin o; git checkout -q topic; echo z>z; git add z; git commit -qm z; git merge -q --no-commit --no-ff o", refuse},
		{"merge-conflict", conflict, refuse},
		{"merge-resolved", conflict + resolve, refuse},
		{"cherry-pick-resolved", other + back + "git cherry-pick o || true; " + resolve, refuse},
		{"cherry-pick-series", other + "echo q>q; git add q; git commit -qm q; " + back + "git cherry-pick main..o || true; " + resolve, refuse},
		{"revert-uncommitted", clone + "git revert --no-commit HEAD", refuse},
		{"rebase-stopped", clone + "echo z>z; git add z; git commit -qm z; GIT_SEQUENCE_EDITOR='sed -i.bak s/pick/edit/' git rebase -q -i main; echo y>>z", refuse},
		{"am-stopped", other + "git format-patch -q -1 --stdout >$T/p; " + back + "git am -q $T/p || true", refuse},
		{"bisect", clone + "echo z>z; git add z; git commit -qm z; git bisect start; git bisect bad", refuse},
		{"assume-unchanged", clone + "git update-index --assume-unchanged a.txt; echo x>>a.txt", refuse},
		{"skip-worktree-changed", clone + "git update-index --skip-worktree a.txt; echo x>>a.txt", refuse},
		{"sparse", clone + "git sparse-checkout set dir; echo n>dir/new.txt", move},
		{"sparse-index", clone + "mkdir big; echo 1 >big/1; git add .; git commit -qm big; git sparse-checkout set --sparse-index dir; echo n>dir/new.txt", move},
		{"partial-clone-sparse", partial + "echo n>dir/new.txt", move},
		{"shallow", shallow, move},
		{"shallow-unpushed", shallow + "git add .; git commit -qm n; echo m>>new.txt", move},
		{"shared-alternates", "git clone -q --shared $T/repo.git $W; cd $W; git checkout -q -b topic; echo n>new.txt", move},
		{"autocrlf-true", clone + `git config core.autocrlf true; printf 'x\r\ny\r\n'>crlf.txt; printf 'q\r\nq\n'>a.txt`, move},
		{"attr-crlf", clone + `echo '*.txt text eol=crlf'>.gitattributes; printf 'x\r\ny\r\n'>crlf.txt`, move},
		{"attr-text-mixed", clone + `echo '*.txt text'>.gitattributes; printf 'x\r\ny\n'>mix.txt`, refuse},
		{"attr-ident", clone + `echo '*.txt ident'>.gitattributes; printf '$Id: hello$\n'>id.txt`, refuse},
		{"filter-lfs", clone + `echo '*.bin filter=lfs diff=lfs merge=lfs -text'>.gitattributes; printf 'raw\r\n'>x.bin; git config filter.lfs.clean 'sed s/raw/ptr/'; git config filter.lfs.required true`, move},
		{"dir-to-symlink-outside", clone + outside, move},
		{"file-to-dir", clone + "rm a.txt; mkdir a.txt; echo n>a.txt/n", move},
		{"dir-to-file", clone + "rm -r dir; echo n>dir", move},
		{"tracked-to-fifo", clone + "rm a.txt; mkfifo a.txt", refuse},
		{"untracked-fifo", clone + "mkfifo pipe", refuse},
		{"unreadable-file", clone + "echo n>n; chmod 000 n", refuse},
		{"unreadable-dir", clone + "mkdir d2; echo n>d2/n; chmod 000 d2", refuse},
		{"unreadable-tracked-dir", clone + "echo x>>dir/b.txt; chmod 000 dir", refuse},
		{"empty-dir", clone + "mkdir empty", "empty"},
		{"index-lock", clone + "touch .git/index.lock; echo n>n", refuse},
		{"missing-index", clone + "rm .git/index", move},
		{"split-index", clone + "git update-index --split-index; echo s>s; git add s; echo n>n", move},
		{"ignored-by-info-exclude", clone + "echo loc>>.git/info/exclude; echo n>loc", "loc"},
		{"ignored-file", clone + "echo n>ign", "ign"},
		{"force-added-ignored", clone + "echo n>ign; git add -f ign; echo m>>ign", move},
		{"embedded-clean", clone + "git clone -q $T/lib.git emb", refuse},
		{"embedded-dirty", clone + "git clone -q $T/lib.git emb; echo d>emb/draft", refuse},
		{"embedded-ignored-dirty", clone + "git clone -q $T/lib.git ign; echo d>ign/draft", "ign"},
		{"embedded-staged-gitlink", clone + "git clone -q $T/lib.git emb; git add emb; echo d>emb/draft", refuse},
		{"embedded-no-commit", clone + "git init -q emb; echo d>emb/draft", refuse},
		{"sub-clean", sub, refuse},
		{"sub-uninit", sub + "git submodule --quiet deinit -f sub", "sub"},
		{"sub-untracked", sub + "echo d>sub/draft", refuse},
		{"sub-modified", sub + "echo d>>sub/lib.txt", refuse},
		{"sub-staged", sub + "echo d>>sub/lib.txt; git -C sub add .", refuse},
		{"sub-ignored-file", sub + "echo '*.o'>>.git/modules/sub/info/exclude; echo d>sub/x.o", refuse},
		{"sub-advanced", sub + advance, refuse},
		{"sub-advanced-staged", sub + advance + "git add sub", refuse},
		{"sub-advanced-committed-unpushed", sub + advance + "git commit -qam adv", refuse},
		{"sub-stash", sub + "echo d>>sub/lib.txt; git -C sub stash -q", refuse},
		{"sub-other-branch", sub + "cd sub; git checkout -q -b x; echo d>>lib.txt; git commit -qam x; git checkout -q main", refuse},
		{"sub-ignore-all-dirty", sub + "git config submodule.sub.ignore all; echo d>sub/draft", refuse},
		{"sub-dir-removed", sub + "rm -rf sub", refuse},
		{"sub-replaced-by-file", sub + "rm -rf sub; echo f>sub", refuse},
		{"sub-uninit-with-files", sub + "git submodule --quiet deinit -f sub; echo d>sub/draft", refuse},
		{"sub-git-rm-cached", sub + "git rm -q --cached sub; echo d>sub/draft", refuse},
		{"sha256-repo", "git init -q --bare --object-format=sha256 $T/r2.git; git init -q --object-format=sha256 $W; cd $W; git remote add origin $T/r2.git; echo a>a.txt; git add .; git commit -qm a; git push -q origin HEAD:main; git checkout -q -b topic; echo n>new.txt", refuse},
		{"replace-ref", clone + "git replace HEAD HEAD~1; echo n>new.txt", refuse},
		{"local-config", clone + "git config user.name me; git remote add up $T/lib.git", move},
		{"mode-change", clone + "chmod +x a.txt; chmod -x run.sh", move},
		{"symlink-dangling", clone + "ln -s /nowhere l; ln -s a.txt m", move},
		{"odd-names", clone + `printf n>$'new\nline'; printf n>' lead'; printf n>$'t\tab'; printf n>-dash; printf n>'q"q'; printf n>é`, move},
		{"partial-missing-blobs", "mkdir big; echo 1 >big/1; echo 2 >big/2; git add .; git commit -qm big; git push -q origin HEAD:main; " + partial + "echo n>dir/new.txt", move},
		{"partial-missing-old-blobs-committed", "mkdir big; echo 1 >big/1; git add .; git commit -qm big; git push -q origin HEAD:main; " + partial + "echo n>dir/new.txt; git add dir/new.txt; git commit -qm n; echo m>>a.txt", move},
		{"dir-symlink-outside-ignored", clone + "echo dir>>.gitignore; " + outside, "dir"},
		{"dir-symlink-dangling", clone + "rm -r dir; ln -s /nowhere dir", move},
		{"dir-symlink-inside", clone + "mv dir dir2; ln -s dir2 dir", move},
		{"sub-nested-dirty", "git init -q --bare $T/mid.git; git clone -q $T/mid.git $T/m0; cd $T/m0; git submodule --quiet add $T/lib.git in; git commit -qm m; git push -q origin HEAD:main; " + clone + "git submodule --quiet add $T/mid.git sub; git submodule --quiet update --init --recursive; git commit -qm sub; echo d>sub/in/draft", refuse},
		{"sub-pinned-old", sub + "(cd $T/lib0; echo more >>lib.txt; git commit -qam 2; git push -q origin HEAD:main); git -C sub fetch -q; git -C sub merge -q --ff-only origin/main; git add sub; git commit -qm up; git -C sub checkout -q HEAD~1", refuse},
		{"sub-merge-in-progress", sub + "cd sub; git checkout -q -b x; git commit -q --allow-empty -m x; git push -q origin x; git checkout -q main; git merge -q --no-ff --no-commit x", refuse},
		{"sub-hidden-change", sub + "git -C sub update-index --assume-unchanged lib.txt; echo d>>sub/lib.txt", refuse},
		{"sub-dotgit-gone", sub + "rm sub/.git; echo d>sub/draft", refuse},
		{"sub-exec-config", sub + `git -C sub config core.fsmonitor "touch $T/PWNED"; git -C sub config filter.x.clean "touch $T/PWNED"; echo '* filter=x'>sub/.gitattributes; echo d>>sub/lib.txt`, refuse},
		{"embedded-in-ignored-dir", clone + "mkdir ign; git clone -q $T/lib.git ign/dep", "ign/dep"},
		{"embedded-two-levels", "mkdir $W; git clone -q $T/repo.git $W/r; cd $W/r; git checkout -q -b topic; git clone -q $T/lib.git emb; echo d>emb/draft", refuse},
		{"embedded-worktree-inside", clone + "git worktree add -q -b wt wt; echo d>wt/draft", refuse},
		{"broken-dotgit-file-inside-outer", realRepo + "mkdir dir/w; echo 'gitdir: /nowhere'>dir/w/.git; echo n>dir/w/n; echo $T/real/dir/w >$T/root", refuse},
		{"nested-empty-dotgit-in-workarea", realRepo + "mkdir -p dir/w/p/.git; echo n>dir/w/p/n; echo $T/real/dir/w >$T/root", refuse},
		{"same-remote-twice", "mkdir $W; for r in x y; do git clone -q $T/repo.git $W/$r; (cd $W/$r; git checkout -q -b $r; echo $r>new.txt); done", refuse},
		{"clean-readonly-sibling-detached", "mkdir $W; git clone -q $T/repo.git $W/x; (cd $W/x; git checkout -q -b x; echo n>new.txt); git clone -q --depth 1 file://$T/lib.git $W/sib; git -C $W/sib checkout -q --detach", refuse},
		{"worktree-config-sparse", clone + "git config extensions.worktreeConfig true; git config --worktree core.worktree $T/else; mkdir $T/else; echo n>$T/else/new.txt", refuse},
		{"stash-in-linked-worktree-by-other", mainRepo + "echo x>>a.txt; git stash -q; " + linked + "echo n>new.txt", move},
		{"stash-in-linked-worktree-own", mainRepo + linked + "echo n>>a.txt; git stash -q", refuse},
		{"fetched-tag-off-branch", "git checkout -q --detach; echo r>r; git add r; git commit -qm r; git tag v1; git push -q origin v1; " + clone + "echo n>new.txt", move},
		{"unpushed-branch-then-hard-reset", clone + "git branch keep; git checkout -q keep; echo o>o; git add o; git commit -qm o; git checkout -q topic; git branch -D keep", move},
		{"squash-merge-staged", clone + "git checkout -q -b o main; echo o>o; git add o; git commit -qm o; git push -q origin o; git checkout -q topic; git merge -q --squash o", refuse},
		{"tracked-to-socket", clone + `rm a.txt; python3 -c "import socket;s=socket.socket(socket.AF_UNIX);s.bind('a.txt')"`, refuse},
		{"root-trailing-dot-slash", clone + `echo n>new.txt; echo "$W/./" >$T/root`, move},
		{"ignored-tracked-change", clone + "echo a.txt>>.gitignore; echo x>>a.txt", move},
		{"case-only-rename", clone + "git mv a.txt A.txt; echo x>>A.txt", move},
		{"branch-slash-name", clone + "git checkout -q -b feat/x.y_z; echo n>new.txt", move},
		{"embedded-hidden-change", clone + "git clone -q $T/lib.git emb; git -C emb update-index --skip-worktree lib.txt; echo d>>emb/lib.txt", refuse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			checkMoveFolder(t, tc.name, tc.setup, tc.want)
		})
	}
}

func checkMoveFolder(t *testing.T, name, setup, want string) {
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	if os.Geteuid() == 0 && strings.HasPrefix(name, "unreadable") {
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		// Pass an open descriptor because Go's build directory is private.
		bin, err := os.Open(exe)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = bin.Close() }()
		var cmd *exec.Cmd
		switch name {
		case "unreadable-file":
			cmd = exec.CommandContext(ctx, "/dev/fd/3", "-test.run=^TestMoveWorkFolder$/^unreadable-file$")
		case "unreadable-dir":
			cmd = exec.CommandContext(ctx, "/dev/fd/3", "-test.run=^TestMoveWorkFolder$/^unreadable-dir$")
		case "unreadable-tracked-dir":
			cmd = exec.CommandContext(ctx, "/dev/fd/3", "-test.run=^TestMoveWorkFolder$/^unreadable-tracked-dir$")
		default:
			t.Fatal("unknown permission case")
		}
		cmd.ExtraFiles = []*os.File{bin}
		cmd.Dir = "/tmp"
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=/tmp"}
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 65534, Gid: 65534}}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "work")
	cmd := exec.CommandContext(ctx, "bash", "-e")
	cmd.Stdin = strings.NewReader(moveSeed + setup + "\n")
	cmd.Env = []string{"T=" + dir, "W=" + root, "PATH=" + os.Getenv("PATH")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("setup: %v %s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "root")); err == nil {
		root = strings.TrimSpace(string(b))
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if strings.HasPrefix(name, "unreadable") {
		t.Cleanup(func() {
			folder, err := os.OpenRoot(root)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = folder.Close() }()
			for _, p := range []string{"dir", "d2", "n"} {
				_ = folder.Chmod(p, 0o700)
			}
		})
	}
	sess, err := ptyhost.Spawn(ptyhost.Spec{Command: []string{"cat"}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Stop(ctx) }()
	d := &Daemon{}
	if err := d.RegisterMoveSession(&MoveSessionBinding{SessionID: "live", Class: MoveSessionClassPTY, WorkareaRoot: root, Handle: &daemonMovePTYHandle{sess: sess}}); err != nil {
		t.Fatal(err)
	}
	res, err := d.StopForMove(ctx, StopForMoveRequest{SessionID: "live", MoveID: "folder", PTYQuietInterval: time.Millisecond})
	if _, e := os.Stat(filepath.Join(dir, "PWNED")); !os.IsNotExist(e) {
		t.Error("executed local configuration")
	}
	if want == "!" {
		var refusal *runner.MoveStopRefusalError
		if !errors.As(err, &refusal) || refusal.Code != runner.MoveRefusalCheckpointPushFailed {
			t.Errorf("expected checkpoint refusal, got %v", err)
		}
		reason := map[string]string{
			"unknown-git-state":        "JJ_STATE",
			"index-lock":               "a Git command is running or was interrupted",
			"sub-inner-staged-pointer": "populated submodule",
			"notes":                    "refs/notes/",
			"worktree-ref":             "refs/worktree/",
			"grafts":                   "info/grafts",
			"filemode-false":           "executable bit",
			"linked-common-lock":       "config.lock",
			"dangling-grafts":          "info/grafts",
		}[name]
		if strings.HasPrefix(name, "case-mv-") || name == "nfd-name" || name == "nfc-to-nfd" {
			reason = "run git mv or git add, then move again"
		}
		if reason != "" && (err == nil || !strings.Contains(err.Error(), reason)) {
			t.Errorf("missing %q in refusal: %v", reason, err)
		}
		if _, err := sess.WriteInput([]byte("alive\n")); err != nil || sess.InputFrozen() {
			t.Error("input unavailable")
		}
		remotes, err := filepath.Glob(filepath.Join(dir, "*.git"))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range remotes {
			if runMoveTestGit(t, r, "for-each-ref", worktree.MoveCheckpointRefPrefix) != "" {
				t.Error("reference remains")
			}
		}
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	src, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	names := strings.Fields(want)
	if want == "*" {
		names = nil
		for path := range moveSnapshot(t, src, nil, true) {
			names = append(names, path)
		}
		slices.Sort(names)
	}
	if !slices.Equal(res.NotCrossed, names) {
		t.Errorf("omitted %q want %q", res.NotCrossed, names)
	}
	switch name {
	case "root-no-repo-files", "root-link-to-repo-inside", "root-bare-inside":
		if len(res.Checkpoint.Repos) != 0 {
			t.Error("unexpected repository")
		}
		return
	case "root-symlink-parent-of-repo":
		src = filepath.Join(src, "r")
	}
	if len(res.Checkpoint.Repos) != 1 {
		t.Fatal("missing repository")
	}
	dst := filepath.Join(dir, "successor")
	_, err = worktree.MaterializeFromMoveCheckpoint(ctx, worktree.MaterializeMoveCheckpointSpec{TargetDir: dst, RemoteURL: filepath.Join(dir, "repo.git"), MoveID: "folder"})
	if err != nil {
		t.Fatal(err)
	}
	// Expand absent sparse paths before comparing the full successor.
	switch name {
	case "sparse", "sparse-index", "partial-clone-sparse", "partial-missing-blobs", "partial-missing-old-blobs-committed", "sparse-nocone", "sparse-dirty-outside":
		runMoveTestGit(t, src, "sparse-checkout", "disable")
	}
	if !reflect.DeepEqual(moveSnapshot(t, src, names, false), moveSnapshot(t, dst, nil, false)) {
		t.Error("working files, modes or links differ")
	}
	for _, args := range [][]string{{"rev-parse", "HEAD"}, {"symbolic-ref", "HEAD"}, {"ls-files", "--stage", "-z"}, {"status", "--porcelain", "-z", "-uall", "--ignore-submodules=none"}} {
		a, b := runMoveTestGit(t, src, args...), runMoveTestGit(t, dst, args...)
		if a != b {
			t.Errorf("%v: %q != %q", args, a, b)
		}
	}
}

func moveSnapshot(t *testing.T, root string, omit []string, includeEmpty bool) map[string]string {
	files := map[string]string{}
	folder, err := os.OpenRoot(filepath.Clean(root))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = folder.Close() }()
	err = fs.WalkDir(folder.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == ".git" || slices.Contains(omit, p) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if includeEmpty && p != "." && d.IsDir() {
			entries, err := fs.ReadDir(folder.FS(), p)
			if err != nil {
				return err
			}
			if len(entries) == 0 {
				files[p] = "empty folder"
			}
		}
		if d.Type()&os.ModeSymlink != 0 {
			target, err := folder.Readlink(p)
			files[p] = "link " + target
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := folder.ReadFile(p)
		if err != nil {
			return err
		}
		s := string(b)
		if info.Mode()&0o111 != 0 {
			s = "exec " + s
		} else {
			s = "file " + s
		}
		files[p] = s
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}
