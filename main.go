package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

//go:embed Dockerfile bootstrap.sh prepare.sh rpmbuild.sh install-builddeps.sh asuser.sh
var embedded embed.FS

const dockerRunLabel = "sfosbuild=1"

var archPlatform = map[string]string{
	"aarch64": "linux/arm64",
	"armv7hl": "linux/arm/v7",
	"i486":    "linux/386",
}

type config struct {
	Version     string
	Arches      []string
	Project     string // directory whose tree is packaged
	Pkg         string // spectacle yaml or spec to build
	Output      string
	Rebuild     bool
	InPlace     bool // working tree via rpmbuild --build-in-place; otherwise git archive of HEAD, its history, and local submodules
	Source      bool // rpmbuild -ba and copy SRPMS into the output directory
	Network     bool // rpmbuild container uses the default docker network; otherwise --network=none
	Stamp       bool // append .<committer time>.<rev-list count>.<os version> to Release
	User        bool // --user: container command runs as the host user, with passwordless sudo
	ImagePrefix string
	Root        string // $wd: directory that contains .sfosbuild/
	WorkDir     string // host cwd, used as docker -w
}

func main() {
	log.SetFlags(0)
	log.SetPrefix("sfosbuild: ")
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "shell" {
		return runShell(args[1:])
	}
	if len(args) > 0 && args[0] == "deploy" {
		return runDeploy(args[1:])
	}
	if len(args) > 0 && args[0] == "build" {
		args = args[1:]
	}
	cfg, err := parseArgs(args)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	return runBuild(cfg)
}

func runBuild(cfg *config) error {
	if err := withWorkspace(cfg); err != nil {
		return err
	}
	if err := os.MkdirAll(cfg.Output, 0755); err != nil {
		return err
	}
	outAbs, err := filepath.Abs(cfg.Output)
	if err != nil {
		return err
	}
	if err := buildPkg(cfg, cfg.Pkg, outAbs); err != nil {
		return err
	}
	log.Printf("rpms in %s", outAbs)
	return nil
}

func buildPkg(cfg *config, pkgPath, outAbs string) error {
	meta, err := os.ReadFile(pkgPath)
	if err != nil {
		return err
	}
	text := string(meta)
	name := specField(text, "Name")
	if name == "" {
		return fmt.Errorf("no Name: in %s", pkgPath)
	}
	version := os.Getenv("RPM_VERSION")
	if version == "" {
		version = specField(text, "Version")
	}
	if version == "" {
		return fmt.Errorf("no Version: in %s (or RPM_VERSION)", pkgPath)
	}
	var releaseSuffix string
	if cfg.Stamp {
		releaseSuffix, err = releaseStamp(cfg.Project, cfg.Version)
		if err != nil {
			return err
		}
		stamped, err := patchRelease(text, releaseSuffix)
		if err != nil {
			return fmt.Errorf("no Release: in %s", pkgPath)
		}
		log.Printf("release %s", specField(stamped, "Release"))
	}
	var sourceTar string
	if !cfg.InPlace {
		tarPath, tarCleanup, err := writeGitArchive(cfg.Project, name, version)
		if err != nil {
			return err
		}
		defer tarCleanup()
		sourceTar = tarPath
		log.Printf("source %s", filepath.Base(sourceTar))
	}
	for _, arch := range cfg.Arches {
		log.Printf("%s %s %s", cfg.Version, arch, name)
		if err := buildArch(cfg, arch, pkgPath, text, name, version, outAbs, sourceTar, releaseSuffix); err != nil {
			return fmt.Errorf("%s: %w", arch, err)
		}
	}
	return nil
}

func runDeploy(args []string) error {
	cfg, userHost, err := parseDeployArgs(args)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	arch, err := remoteArch(userHost)
	if err != nil {
		return fmt.Errorf("%s arch: %w", userHost, err)
	}
	version, err := remoteVersion(userHost)
	if err != nil {
		return fmt.Errorf("%s version: %w", userHost, err)
	}
	log.Printf("%s is %s %s", userHost, arch, version)
	cfg.Version = version
	cfg.Arches = []string{arch}
	if err := runBuild(cfg); err != nil {
		return err
	}
	outAbs, err := filepath.Abs(cfg.Output)
	if err != nil {
		return err
	}
	meta, err := os.ReadFile(cfg.Pkg)
	if err != nil {
		return err
	}
	pkgName := specField(string(meta), "Name")
	if pkgName == "" {
		return fmt.Errorf("no Name: in %s", cfg.Pkg)
	}
	pkgVersion := os.Getenv("RPM_VERSION")
	if pkgVersion == "" {
		pkgVersion = specField(string(meta), "Version")
	}
	if pkgVersion == "" {
		return fmt.Errorf("no Version: in %s (or RPM_VERSION)", cfg.Pkg)
	}
	rpms, err := findDeployRPMs(outAbs, pkgName, pkgVersion, arch)
	if err != nil {
		return err
	}
	for _, rpm := range rpms {
		if err := installRPM(userHost, rpm); err != nil {
			return err
		}
	}
	return nil
}

func usage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  sfosbuild [options] <sfos-version> <arch[,arch...]|all> <yaml>
  sfosbuild build [options] <sfos-version> <arch[,arch...]|all> <yaml>
  sfosbuild shell [options] <sfos-version> <arch> <yaml> [command...]
  sfosbuild deploy [options] <user@host> <yaml>

Build Sailfish OS RPMs, deploy to a device, or open a shell in a release rootfs.

Workspace:
  Walks up from the current directory looking for .sfosbuild/. That directory
  is $wd (the workspace root). If it is not found, sfosbuild exits. Every
  docker build and run is done in that workspace: image hooks come from
  $wd/.sfosbuild/image/, and shell mounts $wd at the same path. On every
  docker run (build and shell), ~/.cache/simplybs/ is mounted at the same
  path, and container /root is bound to
  ~/.cache/sfosbuild/<version>/<arch>/m_root.

  .sfosbuild/image/*.sh
      Run during image build, in sorted order, after the rootfs is installed
      from the release repositories. The image is rebuilt when these scripts
      change (or with --rebuild).

Commands:
  build (default)  Package a project with specify + rpmbuild
  deploy           ssh uname -m and /etc/os-release, build from git HEAD, install the RPMs for that architecture
                   device ~/.sfosbuild-os-version (x.x.x.x) overrides the probed OS version
                   --in-place builds the working tree instead
  shell            docker run -i -t -v ~/.cache/simplybs:~/.cache/simplybs -v $wd:$wd -v m_root:/root -w $PWD
                   Installs the package BuildRequires into the same cached image layer build uses, then starts there.
                   No command -> interactive sh -i. Rebuilds the image if hooks or build requires changed.
                   --user runs that command as the host user, with passwordless sudo.

Examples:
  sfosbuild 5.1.0.11 aarch64 ./my_sfos_source/rpm/app.yaml
  sfosbuild 5.1.0.11 all ./my_sfos_source/rpm/app.yaml
  sfosbuild shell 5.1.0.11 aarch64 ./my_sfos_source/rpm/app.yaml
  sfosbuild shell 5.1.0.11 i486 ./my_sfos_source/rpm/app.yaml uname -m
  sfosbuild shell 5.1.0.11 i486 ./my_sfos_source/rpm/app.yaml sh -c 'pwd; ls'
  sfosbuild deploy defaultuser@192.168.1.177 ./my_sfos_source/rpm/app.yaml

Options:
  -o, --output DIR     RPM output directory (default: <project>/rpms)
  --in-place           rpmbuild --build-in-place on the working tree
  --source             also build the .src.rpm and copy SRPMS to the output directory
  --network            let the rpmbuild container reach the internet
  --user               run container commands as the host user, with passwordless sudo
  --rebuild            rebuild rootfs images even if they exist
  --stamp              append .<committer time>.<rev-list count>.<os version> to Release
  --image-prefix NAME  docker image prefix (default: sfosbuild)
  -h, --help           show this help

Architectures: aarch64, armv7hl (armv7a), i486, all
  shell takes a single arch (not all).

The package argument is one spectacle yaml or rpm spec. A file inside rpm/
packages the directory that contains rpm/. Any other file packages the
directory that contains it. specify runs in the image to generate the
spec. build packages the git HEAD tree as a .tar.bz2 Source0, with a gc'd
.git of that commit's history and no other refs. Submodule commits recorded
in that tree are packed too, each as a clone would check them out: detached
at the recorded commit, with that commit's history only. A commit that is not
in the local module git dir is fetched. update=none in .gitmodules is ignored,
so a clean clone still packs those submodules. A spec Source0, or the first Sources
entry in a yaml, that names another tar compression is rewritten to
.tar.bz2. Other Source and Patch files named by the spec are copied too,
when they sit next to the spec. specify's %{name}.yaml and %{name}-rpmlintrc
tags are dropped when those files are absent. The rest of the tree is not. It then runs
a clean rpmbuild. That container runs with --network=none unless --network
is set. Rootfs setup and build-requires install still use the network.
shell installs those same BuildRequires, then runs the command in that image.
--user adds the host user in the container, grants that user passwordless
sudo, and runs rpmbuild or the shell command as that user.
The rootfs for a version is installed from the public release repositories
(jolla, hotfixes, sdk, adaptation-common), not from a Platform SDK target
tarball.
--in-place uses rpmbuild --build-in-place on the working tree. Drop the
previous arch's build tree first (make clean and make distclean) so that
cache is not packaged. deploy packs git HEAD as Source0 unless --in-place
is set.
Images are tagged <prefix>_<workspace>:<version>-<arch>, where
<workspace> is the directory that contains .sfosbuild/.
`)
}

func parseFlags(args []string) (*config, []string, error) {
	cfg := &config{ImagePrefix: getenv("SFOSBUILD_IMAGE_PREFIX", "sfosbuild")}
	i := 0
	for ; i < len(args); i++ {
		a := args[i]
		if a == "-" || !strings.HasPrefix(a, "-") {
			break
		}
		switch {
		case a == "-h" || a == "--help":
			usage(os.Stdout)
			return nil, nil, nil
		case a == "--in-place" || a == "-in-place":
			cfg.InPlace = true
		case a == "--source":
			cfg.Source = true
		case a == "--network":
			cfg.Network = true
		case a == "--user":
			cfg.User = true
		case a == "--rebuild":
			cfg.Rebuild = true
		case a == "--stamp":
			cfg.Stamp = true
		case a == "-o" || a == "--output":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("%s needs an argument", a)
			}
			i++
			cfg.Output = args[i]
		case a == "--image-prefix":
			if i+1 >= len(args) {
				return nil, nil, fmt.Errorf("%s needs an argument", a)
			}
			i++
			cfg.ImagePrefix = args[i]
		case strings.HasPrefix(a, "-o"):
			cfg.Output = strings.TrimPrefix(a, "-o")
		default:
			return nil, nil, fmt.Errorf("unknown flag %s", a)
		}
	}
	return cfg, args[i:], nil
}

func parseArgs(args []string) (*config, error) {
	cfg, pos, err := parseFlags(args)
	if err != nil || cfg == nil {
		return cfg, err
	}
	if len(pos) != 3 {
		usage(os.Stderr)
		return nil, fmt.Errorf("want: <sfos-version> <arch|all> <yaml>")
	}
	cfg.Version = pos[0]
	arches, err := parseArches(pos[1])
	if err != nil {
		return nil, err
	}
	cfg.Arches = arches
	project, pkg, err := resolveTarget(pos[2])
	if err != nil {
		return nil, err
	}
	cfg.Project = project
	cfg.Pkg = pkg
	if cfg.Output == "" {
		cfg.Output = filepath.Join(project, "rpms")
	}
	return cfg, nil
}

// resolveTarget requires a spectacle yaml or rpm spec. The project directory
// is the parent of rpm/ when the file lives there, otherwise the file's directory.
func resolveTarget(path string) (project, pkg string, err error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", "", err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", "", err
	}
	if st.IsDir() {
		return "", "", fmt.Errorf("%s is a directory; pass the yaml or spec file to build", abs)
	}
	switch strings.ToLower(filepath.Ext(abs)) {
	case ".yaml", ".spec":
	default:
		return "", "", fmt.Errorf("%s must be a .yaml or .spec file", abs)
	}
	dir := filepath.Dir(abs)
	if filepath.Base(dir) == "rpm" {
		dir = filepath.Dir(dir)
	}
	return dir, abs, nil
}

func parseDeployArgs(args []string) (*config, string, error) {
	cfg, pos, err := parseFlags(args)
	if err != nil || cfg == nil {
		return cfg, "", err
	}
	if len(pos) != 2 {
		usage(os.Stderr)
		return nil, "", fmt.Errorf("want: sfosbuild deploy <user@host> <yaml>")
	}
	userHost := pos[0]
	if !strings.Contains(userHost, "@") {
		return nil, "", fmt.Errorf("want user@host, got %q", userHost)
	}
	project, pkg, err := resolveTarget(pos[1])
	if err != nil {
		return nil, "", err
	}
	cfg.Project = project
	cfg.Pkg = pkg
	if cfg.Output == "" {
		cfg.Output = filepath.Join(project, "rpms")
	}
	return cfg, userHost, nil
}

func parseShellArgs(args []string) (*config, []string, error) {
	cfg, pos, err := parseFlags(args)
	if err != nil || cfg == nil {
		return cfg, nil, err
	}
	if len(pos) < 2 {
		usage(os.Stderr)
		return nil, nil, fmt.Errorf("want: sfosbuild shell <sfos-version> <arch> <yaml> [command...]")
	}
	if pos[1] == "all" {
		return nil, nil, fmt.Errorf("shell needs a single arch, not all")
	}
	cfg.Version = pos[0]
	arch, err := normalizeArch(pos[1])
	if err != nil {
		return nil, nil, err
	}
	cfg.Arches = []string{arch}
	if len(pos) < 3 {
		usage(os.Stderr)
		return nil, nil, fmt.Errorf("want: sfosbuild shell <sfos-version> <arch> <yaml> [command...]")
	}
	project, pkg, err := resolveTarget(pos[2])
	if err != nil {
		return nil, nil, err
	}
	cfg.Project = project
	cfg.Pkg = pkg
	return cfg, pos[3:], nil
}

func withWorkspace(cfg *config) error {
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cfg.WorkDir = cwd
	root, err := findRoot(cwd)
	if err != nil {
		return err
	}
	cfg.Root = root
	rel, err := filepath.Rel(root, cwd)
	if err != nil || strings.HasPrefix(rel, "..") {
		return fmt.Errorf("cwd %s is not inside workspace %s", cwd, root)
	}
	log.Printf("workspace %s", root)
	return nil
}

func findRoot(start string) (string, error) {
	dir, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		st, err := os.Stat(filepath.Join(dir, ".sfosbuild"))
		if err == nil && st.IsDir() {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no .sfosbuild/ (walked up from %s)", start)
		}
		dir = parent
	}
}

func imageScriptPaths(root string) []string {
	matches, err := filepath.Glob(filepath.Join(root, ".sfosbuild", "image", "*.sh"))
	if err != nil {
		return nil
	}
	sort.Strings(matches)
	return matches
}

const imageHooksMarker = "# @@sfosbuild-image-hooks@@\n"

func imageHooksDockerfile(scripts []string) string {
	if len(scripts) == 0 {
		return ""
	}
	var b strings.Builder
	for _, s := range scripts {
		base := filepath.Base(s)
		fmt.Fprintf(&b, "COPY image-scripts/%s /tmp/sfosbuild-image/%s\n", base, base)
		fmt.Fprintf(&b, "RUN echo \"sfosbuild: image hook %s\" && sh /tmp/sfosbuild-image/%s\n\n", base, base)
	}
	return b.String()
}

func imageScriptsHash(root string) string {
	h := sha256.New()
	// The rootfs recipe is part of the image identity, so an existing SDK
	// target image is rebuilt when the way the rootfs is installed changes.
	for _, name := range []string{"Dockerfile", "bootstrap.sh", "prepare.sh"} {
		data, err := embedded.ReadFile(name)
		if err != nil {
			io.WriteString(h, name)
			io.WriteString(h, err.Error())
		} else {
			io.WriteString(h, name)
			h.Write(data)
		}
		h.Write([]byte{0})
	}
	for _, f := range imageScriptPaths(root) {
		io.WriteString(h, filepath.Base(f))
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		h.Write(data)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func runShell(args []string) error {
	cfg, cmd, err := parseShellArgs(args)
	if err != nil {
		return err
	}
	if cfg == nil {
		return nil
	}
	if err := withWorkspace(cfg); err != nil {
		return err
	}
	arch := cfg.Arches[0]
	if err := ensureImage(cfg, arch); err != nil {
		return err
	}
	metaBytes, err := os.ReadFile(cfg.Pkg)
	if err != nil {
		return err
	}
	meta := string(metaBytes)
	name := specField(meta, "Name")
	if name == "" {
		return fmt.Errorf("no Name: in %s", cfg.Pkg)
	}
	version := os.Getenv("RPM_VERSION")
	if version == "" {
		version = specField(meta, "Version")
	}
	if version == "" {
		return fmt.Errorf("no Version: in %s (or RPM_VERSION)", cfg.Pkg)
	}
	tag, err := ensureBuildDepsImage(cfg, arch, cfg.Pkg, meta, name, version)
	if err != nil {
		return err
	}
	merRoot, err := ensureMerRoot(cfg.Version, arch)
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := prepareHostMounts(home); err != nil {
		return err
	}
	asUserScript, cleanupUser, err := prepareUserScript(cfg.User)
	if err != nil {
		return err
	}
	defer cleanupUser()
	dargs := dockerShellArgs(tag, archPlatform[arch], arch, cfg.Root, cfg.WorkDir, merRoot, home, asUserScript, cmd, len(cmd) == 0)
	c := dockerCmd(dargs...)
	c.Stdin = os.Stdin
	return runCmd(c)
}

func dockerShellArgs(tag, platform, arch, wd, workdir, merRoot, home, asUserScript string, cmd []string, tty bool) []string {
	args := []string{"run", "--rm", "-i"}
	if tty {
		args = append(args, "-t")
	}
	args = append(args,
		"--label", dockerRunLabel,
		"--platform", platform,
		"-e", "SFOS_ARCH="+arch,
	)
	args = append(args, commonMountArgs(home)...)
	args = append(args,
		"-v", wd+":"+wd,
		"-v", merRoot+":/root",
		"-w", workdir,
	)
	args = append(args, asUserDockerArgs(home, asUserScript)...)
	args = append(args, tag)
	if len(cmd) == 0 {
		cmd = []string{"sh", "-i"}
	}
	return append(args, commandWithUser(asUserScript, cmd)...)
}

func parseArches(s string) ([]string, error) {
	s = strings.TrimSpace(s)
	if s == "all" {
		return []string{"aarch64", "armv7hl", "i486"}, nil
	}
	var out []string
	seen := map[string]bool{}
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		a, err := normalizeArch(p)
		if err != nil {
			return nil, err
		}
		if !seen[a] {
			seen[a] = true
			out = append(out, a)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no architectures")
	}
	return out, nil
}

func normalizeArch(s string) (string, error) {
	switch strings.ToLower(s) {
	case "aarch64", "arm64":
		return "aarch64", nil
	case "armv7hl", "armv7a", "armv7l", "armv7", "arm":
		return "armv7hl", nil
	case "i486", "i386", "386", "x86":
		return "i486", nil
	default:
		return "", fmt.Errorf("unknown arch %q (aarch64, armv7hl, i486, all)", s)
	}
}

func imageRepo(prefix, root string) string {
	return prefix + "_" + sanitizeImageName(filepath.Base(root))
}

// sanitizeImageName maps a directory name to one Docker repository path
// component. Components are lowercase alphanumerics separated by a single
// ".", a single "_", a double "__", or a run of "-". Any other punctuation
// run, including a mix such as "-_", becomes a single "-".
func sanitizeImageName(s string) string {
	s = strings.ToLower(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if isImageAlnum(s[i]) {
			b.WriteByte(s[i])
			i++
			continue
		}
		j := i + 1
		for j < len(s) && !isImageAlnum(s[j]) {
			j++
		}
		if validDockerSeparator(s[i:j]) {
			b.WriteString(s[i:j])
		} else {
			b.WriteByte('-')
		}
		i = j
	}
	out := strings.Trim(b.String(), "-._")
	if out == "" {
		return "workspace"
	}
	return out
}

func isImageAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
}

// validDockerSeparator reports whether run is one of the separators Docker
// allows inside a repository name: ".", "_", "__", or one or more "-".
func validDockerSeparator(run string) bool {
	switch run {
	case ".", "_", "__":
		return true
	}
	if run == "" {
		return false
	}
	for i := 0; i < len(run); i++ {
		if run[i] != '-' {
			return false
		}
	}
	return true
}

func imageTag(prefix, root, version, arch string) string {
	return imageRepo(prefix, root) + ":" + version + "-" + arch
}

func imageBuildTag(prefix, root, version, arch, depsHash string) string {
	return fmt.Sprintf("%s:%s-%s-%s", imageRepo(prefix, root), version, arch, depsHash)
}

func buildDepsHash(meta, version, baseID string) string {
	h := sha256.New()
	h.Write([]byte(patchVersion(meta, version)))
	h.Write([]byte(baseID))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

func specField(spec, field string) string {
	prefix := strings.ToLower(field) + ":"
	for _, line := range strings.Split(spec, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") {
			continue
		}
		if strings.HasPrefix(strings.ToLower(trim), prefix) {
			return specValue(trim[len(field)+1:])
		}
	}
	return ""
}

// specValue is the tag value with a trailing # comment removed.
func specValue(s string) string {
	if i := strings.Index(s, "#"); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

func osReleaseField(content, key string) string {
	prefix := key + "="
	for _, line := range strings.Split(content, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") {
			continue
		}
		if strings.HasPrefix(trim, prefix) {
			v := strings.TrimSpace(trim[len(prefix):])
			return strings.Trim(v, `"'`)
		}
	}
	return ""
}

func patchVersion(spec, version string) string {
	lines := strings.Split(spec, "\n")
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(strings.ToLower(trim), "version:") {
			lines[i] = "Version:    " + version
			break
		}
	}
	return strings.Join(lines, "\n")
}

// releaseStamp is <YYYYMMDDHHMMSS>.<count>.<os version> without a leading dot.
// The time is the committer time of the chosen commit, in UTC. The count is
// git rev-list --count of that same commit. The OS version is the sfos
// version this build targets (x.x.x.x). It trails the commit stamp, so a
// newer commit still wins, and a rebuild of the same commit for a newer OS
// compares newer than the package built before. SFOSBUILD_RELEASE_COMMIT
// selects the commit; otherwise the commit is HEAD.
func releaseStamp(project, osVersion string) (string, error) {
	if !validOSVersion(osVersion) {
		return "", fmt.Errorf("os version %q is not x.x.x.x", osVersion)
	}
	shallow, err := gitOutput(project, "rev-parse", "--is-shallow-repository")
	if err != nil {
		return "", err
	}
	if shallow == "true" {
		return "", fmt.Errorf("%s is a shallow git repository", project)
	}
	rev := os.Getenv("SFOSBUILD_RELEASE_COMMIT")
	if rev == "" {
		rev = "HEAD"
	}
	commit, err := gitOutput(project, "rev-parse", "--verify", rev+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("release commit %s: %w", rev, err)
	}
	ts, err := gitOutput(project, "log", "-1", "--format=%ct", commit)
	if err != nil {
		return "", err
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return "", fmt.Errorf("commit time %q: %w", ts, err)
	}
	when := time.Unix(sec, 0).UTC().Format("20060102150405")
	count, err := gitOutput(project, "rev-list", "--count", commit)
	if err != nil {
		return "", err
	}
	if count == "" {
		return "", fmt.Errorf("empty rev-list count for %s", commit)
	}
	return when + "." + count + "." + osVersion, nil
}

// patchRelease appends .<suffix> to every Release tag. A trailing # comment
// stays after the stamped value. Comment lines and changelog prose are left
// alone. A spec with no Release tag is an error.
func patchRelease(spec, suffix string) (string, error) {
	lines := strings.Split(spec, "\n")
	found := false
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, "#") {
			continue
		}
		if !strings.HasPrefix(strings.ToLower(trim), "release:") {
			continue
		}
		idx := strings.Index(strings.ToLower(line), "release:")
		rest := line[idx+len("release:"):]
		body, comment := rest, ""
		if hash := strings.Index(rest, "#"); hash >= 0 {
			body, comment = rest[:hash], rest[hash:]
		}
		val := strings.TrimSpace(body)
		if val == "" {
			continue
		}
		pad := body[:len(body)-len(strings.TrimLeft(body, " \t"))]
		gap := body[len(pad)+len(val):]
		lines[i] = line[:idx+len("release:")] + pad + val + "." + suffix + gap + comment
		found = true
	}
	if !found {
		return "", fmt.Errorf("no Release:")
	}
	return strings.Join(lines, "\n"), nil
}

// source0Line matches a spec Source or Source0 tag, not Source1 and later.
var source0Line = regexp.MustCompile(`(?i)^(\s*source0?\s*:\s*)(\S+)(.*)$`)

// yamlSourceItem matches the first spectacle Sources list entry.
var yamlSourceItem = regexp.MustCompile(`^(\s*-\s*)(\S+)(.*)$`)

// archiveSuffixes are Source0 tar compressions other than the .tar.bz2 archive
// this tool writes. Longest first, so .tar.gz is not treated as .tar.
var archiveSuffixes = []string{
	".tar.gz", ".tar.xz", ".tar.zst", ".tar.lzma", ".tar.lz", ".tar.z",
	".tgz", ".txz", ".tzst", ".tlz", ".tbz2", ".tbz",
	".zip",
	".tar",
}

// rewriteArchiveSuffix changes a Source0 token that names another archive
// compression to .tar.bz2. Tokens that are already .tar.bz2, or that are not
// archives, are left alone. Surrounding quotes are preserved.
func rewriteArchiveSuffix(token string) (string, bool) {
	quote, body := "", token
	if len(token) >= 2 {
		q := token[0]
		if (q == '\'' || q == '"') && token[len(token)-1] == q {
			quote = token[:1]
			body = token[1 : len(token)-1]
		}
	}
	if body == "" {
		return token, false
	}
	lower := strings.ToLower(body)
	if strings.HasSuffix(lower, ".tar.bz2") {
		return token, false
	}
	for _, suf := range archiveSuffixes {
		if !strings.HasSuffix(lower, suf) {
			continue
		}
		out := body[:len(body)-len(suf)] + ".tar.bz2"
		if quote != "" {
			out = quote + out + quote
		}
		return out, true
	}
	return token, false
}

// patchSourceArchive rewrites Source0 to the .tar.bz2 archive writeGitArchive
// produces. Specs use a Source or Source0 tag. Spectacle yaml uses the first
// Sources list entry. Later sources and patches are unchanged.
func patchSourceArchive(meta string) string {
	lines := strings.Split(meta, "\n")
	section := ""
	patchedList := false
	for i, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			if trim == "" {
				section = ""
			}
			continue
		}
		if m := source0Line.FindStringSubmatch(line); m != nil {
			if rewritten, ok := rewriteArchiveSuffix(m[2]); ok {
				lines[i] = m[1] + rewritten + m[3]
			}
			section = ""
			continue
		}
		key := strings.TrimSuffix(trim, ":")
		if !strings.ContainsAny(key, " \t") && strings.EqualFold(key, "sources") {
			section = "sources"
			patchedList = false
			continue
		}
		if section == "sources" && strings.HasPrefix(trim, "-") {
			if !patchedList {
				patchedList = true
				if m := yamlSourceItem.FindStringSubmatch(line); m != nil {
					if rewritten, ok := rewriteArchiveSuffix(m[2]); ok {
						lines[i] = m[1] + rewritten + m[3]
					}
				}
			}
			continue
		}
		section = ""
	}
	return strings.Join(lines, "\n")
}

func cp(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0644)
}

func writeGitArchive(project, name, version string) (path string, cleanup func(), err error) {
	top, err := gitOutput(project, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", nil, fmt.Errorf("%s is not a git repository (%w)", project, err)
	}
	prefix, err := gitOutput(project, "rev-parse", "--show-prefix")
	if err != nil {
		return "", nil, err
	}
	if dirty, err := gitOutput(project, "status", "--porcelain"); err == nil && strings.TrimSpace(dirty) != "" {
		log.Printf("working tree has uncommitted changes; build uses HEAD")
	}
	work, err := os.MkdirTemp("", "sfosbuild-src-")
	if err != nil {
		return "", nil, err
	}
	cleanup = func() { os.RemoveAll(work) }
	fail := func(err error) (string, func(), error) {
		cleanup()
		return "", nil, err
	}
	tree := "HEAD"
	gitAt, branch := "", ""
	if prefix != "" {
		tree = "HEAD:" + strings.TrimSuffix(prefix, "/")
	} else {
		gitAt = name + "-" + version + "/.git"
		branch, err = headBranch(top, "")
		if err != nil {
			return fail(err)
		}
	}
	tarPath := filepath.Join(work, name+"-"+version+".tar")
	tf, err := os.Create(tarPath)
	if err != nil {
		return fail(err)
	}
	tw := tar.NewWriter(tf)
	archErr := archiveTree(tw, top, "", tree, name+"-"+version+"/", gitAt, false, branch, "", map[string]bool{})
	closeErr := tw.Close()
	fileErr := tf.Close()
	if archErr != nil {
		return fail(archErr)
	}
	if closeErr != nil {
		return fail(closeErr)
	}
	if fileErr != nil {
		return fail(fileErr)
	}
	path = filepath.Join(work, name+"-"+version+".tar.bz2")
	if err := bzip2File(tarPath, path); err != nil {
		return fail(err)
	}
	return path, cleanup, nil
}

// archiveTree packs tree and any gitlinks it records. Submodule contents come
// from the module git dir (.git/modules/...). A recorded commit that is not
// there yet is fetched. update=none does not skip that fetch.
//
// When gitAt is set, the archive also gets a gc'd git dir for this commit:
// history reachable from it, tags that point into that history, and no other
// refs. branch is the superproject branch to leave checked out; an empty
// branch detaches HEAD. absorbed places that git dir in a superproject's
// modules directory and writes a gitdir file in the work tree. origin is the
// submodule URL from .gitmodules.
func archiveTree(tw *tar.Writer, workTree, gitDir, tree, prefix, gitAt string, absorbed bool, branch, origin string, seen map[string]bool) error {
	key := workTree + "\x00" + gitDir + "\x00" + tree
	if seen[key] {
		return fmt.Errorf("submodule cycle at %s", tree)
	}
	seen[key] = true
	if err := copyGitArchive(tw, workTree, gitDir, tree, prefix); err != nil {
		return err
	}
	subs, err := appendSubmodules(tw, workTree, gitDir, tree, prefix, gitAt, seen)
	if err != nil {
		return err
	}
	if gitAt == "" {
		return nil
	}
	return packRepoGit(tw, workTree, gitDir, tree, prefix, gitAt, absorbed, branch, origin, subs)
}

func copyGitArchive(tw *tar.Writer, workTree, gitDir, tree, prefix string) error {
	cmd := gitCmd(workTree, gitDir, "archive", "--format=tar", "--prefix", prefix, tree)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	copyErr := copyTar(tw, stdout)
	waitErr := cmd.Wait()
	if copyErr != nil {
		return copyErr
	}
	if waitErr != nil {
		return fmt.Errorf("git archive: %w", waitErr)
	}
	return nil
}

func copyTar(tw *tar.Writer, r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
}

type gitlink struct {
	sha  string
	path string
}

type packedSub struct {
	name string
	url  string
}

func appendSubmodules(tw *tar.Writer, workTree, gitDir, tree, prefix, parentGit string, seen map[string]bool) ([]packedSub, error) {
	links, err := gitlinks(workTree, gitDir, tree)
	if err != nil || len(links) == 0 {
		return nil, err
	}
	commit, subdir := tree, ""
	if i := strings.Index(tree, ":"); i >= 0 {
		commit, subdir = tree[:i], tree[i+1:]
	}
	mods, err := submoduleMods(workTree, gitDir, commit)
	if err != nil {
		return nil, err
	}
	var packed []packedSub
	for _, link := range links {
		full := link.path
		if subdir != "" {
			full = subdir + "/" + link.path
		}
		mod, ok := mods[full]
		if !ok {
			return nil, fmt.Errorf("gitlink %s has no .gitmodules entry", full)
		}
		subGit, err := submoduleGitDir(workTree, gitDir, mod.name)
		if err != nil {
			return nil, err
		}
		if _, err := gitOutputOpt("", subGit, "cat-file", "-e", link.sha+"^{commit}"); err != nil {
			log.Printf("submodule %s commit %s is not present locally; fetching", full, link.sha)
			if ferr := fetchSubmodule(workTree, gitDir, full); ferr != nil {
				log.Printf("submodule %s: %v", full, ferr)
				log.Printf("submodule %s commit %s is not present locally; skipping", full, link.sha)
				continue
			}
			subGit, err = submoduleGitDir(workTree, gitDir, mod.name)
			if err != nil {
				return nil, err
			}
			if _, err := gitOutputOpt("", subGit, "cat-file", "-e", link.sha+"^{commit}"); err != nil {
				log.Printf("submodule %s commit %s is not present locally; skipping", full, link.sha)
				continue
			}
		}
		log.Printf("submodule %s", full)
		childPrefix := prefix + link.path + "/"
		childGit, childAbsorbed := childGitPlacement(parentGit, childPrefix, mod.name)
		if err := archiveTree(tw, "", subGit, link.sha, childPrefix, childGit, childAbsorbed, "", mod.url, seen); err != nil {
			return nil, err
		}
		packed = append(packed, packedSub{name: mod.name, url: mod.url})
	}
	return packed, nil
}

// childGitPlacement puts a submodule git dir where a recursive clone would.
// Without a superproject git dir, the submodule keeps a standalone .git.
func childGitPlacement(parentGit, childPrefix, name string) (gitAt string, absorbed bool) {
	if parentGit == "" {
		return strings.TrimSuffix(childPrefix, "/") + "/.git", false
	}
	return parentGit + "/modules/" + name, true
}

func gitlinks(workTree, gitDir, tree string) ([]gitlink, error) {
	out, err := gitOutputBytes(workTree, gitDir, "ls-tree", "-r", "-z", tree)
	if err != nil {
		return nil, err
	}
	var links []gitlink
	for _, rec := range bytes.Split(out, []byte{0}) {
		if len(rec) == 0 {
			continue
		}
		tab := bytes.IndexByte(rec, '\t')
		if tab < 0 {
			continue
		}
		fields := strings.Fields(string(rec[:tab]))
		if len(fields) < 3 || fields[0] != "160000" {
			continue
		}
		links = append(links, gitlink{sha: fields[2], path: string(rec[tab+1:])})
	}
	return links, nil
}

type submod struct {
	name string
	url  string
}

func submoduleMods(workTree, gitDir, commit string) (map[string]submod, error) {
	if _, err := gitOutputOpt(workTree, gitDir, "cat-file", "-e", commit+":.gitmodules"); err != nil {
		return map[string]submod{}, nil
	}
	out, err := gitOutputBytes(workTree, gitDir, "show", commit+":.gitmodules")
	if err != nil {
		return nil, err
	}
	return parseGitmodules(string(out)), nil
}

func parseGitmodules(data string) map[string]submod {
	mods := map[string]submod{}
	var name, path, url string
	flush := func() {
		if name != "" && path != "" {
			mods[path] = submod{name: name, url: url}
		}
	}
	for _, line := range strings.Split(data, "\n") {
		trim := strings.TrimSpace(line)
		if strings.HasPrefix(trim, `[submodule "`) && strings.HasSuffix(trim, `"]`) {
			flush()
			name = trim[len(`[submodule "`) : len(trim)-2]
			path, url = "", ""
			continue
		}
		key, val, ok := strings.Cut(trim, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		val = strings.TrimSpace(val)
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		switch key {
		case "path":
			path = val
		case "url":
			url = val
		}
	}
	flush()
	return mods
}

// packRepoGit adds a sanitized git directory for tree at gitAt.
// Objects are only those reachable from the commit. Refs are that commit
// (and, when branch is set, the branch pointing at it) plus tags that point
// into the same history. Reflogs and remotes are dropped, then git gc runs.
func packRepoGit(tw *tar.Writer, workTree, gitDir, tree, prefix, gitAt string, absorbed bool, branch, origin string, subs []packedSub) error {
	if strings.Contains(tree, ":") {
		return fmt.Errorf("git history for %s is not a commit", tree)
	}
	sha, err := gitOutputOpt(workTree, gitDir, "rev-parse", "--verify", tree+"^{commit}")
	if err != nil {
		return err
	}
	dest, err := os.MkdirTemp("", "sfosbuild-git-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dest)
	if err := materializeHistory(dest, repoPath(workTree, gitDir), sha, branch); err != nil {
		return err
	}
	worktree := ""
	if absorbed {
		worktree, err = archiveRel(gitAt, strings.TrimSuffix(prefix, "/"))
		if err != nil {
			return err
		}
	}
	if err := writeRepoConfig(filepath.Join(dest, ".git", "config"), worktree, origin, subs); err != nil {
		return err
	}
	mod := commitTime(dest, "", "HEAD")
	if err := addTreeToTar(tw, filepath.Join(dest, ".git"), gitAt, mod); err != nil {
		return err
	}
	if !absorbed {
		return nil
	}
	rel, err := archiveRel(strings.TrimSuffix(prefix, "/"), gitAt)
	if err != nil {
		return err
	}
	body := "gitdir: " + rel + "\n"
	return writeTarBytes(tw, strings.TrimSuffix(prefix, "/")+"/.git", 0644, mod, []byte(body))
}

func repoPath(workTree, gitDir string) string {
	if gitDir != "" {
		return gitDir
	}
	return workTree
}

// headBranch is the branch HEAD is on, or "" when HEAD is detached.
func headBranch(workTree, gitDir string) (string, error) {
	out, err := gitOutputOpt(workTree, gitDir, "symbolic-ref", "--quiet", "--short", "HEAD")
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 {
			return "", nil
		}
		return "", err
	}
	return out, nil
}

// materializeHistory builds a repo at dest whose only history is sha.
// branch empty leaves HEAD detached. Tags merged into sha are kept.
func materializeHistory(dest, src, sha, branch string) error {
	if err := gitRunIsolated("", "", "init", "-q", "-b", "sfosbuild-init", dest); err != nil {
		return err
	}
	// HEAD must not point at the ref we fetch into.
	if err := gitRunIsolated(dest, "", "symbolic-ref", "HEAD", "refs/sfosbuild/pending"); err != nil {
		return err
	}
	ref := "refs/heads/sfosbuild-export"
	if branch != "" {
		ref = "refs/heads/" + branch
	}
	tags, err := mergedTags(src, sha)
	if err != nil {
		return err
	}
	tags = omitCaseConflicts([]string{ref}, tags)
	specs := make([]string, 0, 1+len(tags))
	specs = append(specs, sha+":"+ref)
	for _, tag := range tags {
		specs = append(specs, tag+":"+tag)
	}
	if err := fetchRefs(dest, src, specs); err != nil {
		if !caseConflictFetch(err) {
			return err
		}
		if err := fetchRefs(dest, src, []string{sha + ":" + ref}); err != nil {
			return err
		}
		for _, tag := range tags {
			if err := fetchRefs(dest, src, []string{tag + ":" + tag}); err != nil {
				if caseConflictFetch(err) {
					log.Printf("skip %s: case conflict", tag)
					continue
				}
				return err
			}
		}
	}
	got, err := gitOutputIsolated(dest, "", "rev-parse", "--verify", ref)
	if err != nil {
		return err
	}
	if got != sha {
		return fmt.Errorf("fetched %s, want %s", got, sha)
	}
	if branch != "" {
		if err := gitRunIsolated(dest, "", "symbolic-ref", "HEAD", ref); err != nil {
			return err
		}
	} else if err := os.WriteFile(filepath.Join(dest, ".git", "HEAD"), []byte(sha+"\n"), 0644); err != nil {
		return err
	}
	if err := gitRunIsolated(dest, "", "read-tree", "HEAD"); err != nil {
		return err
	}
	if branch == "" {
		if err := gitRunIsolated(dest, "", "update-ref", "-d", ref); err != nil {
			return err
		}
	}
	if err := gitRunIsolated(dest, "", "reflog", "expire", "--expire=now", "--all"); err != nil {
		return err
	}
	dropRepoMeta(dest)
	if err := gitRunIsolated(dest, "", "gc", "--prune=now", "-q"); err != nil {
		return err
	}
	dropRepoMeta(dest)
	if _, err := os.Stat(filepath.Join(dest, ".git", "objects", "info", "alternates")); err == nil {
		return fmt.Errorf("embedded git still uses alternates")
	}
	return nil
}

func fetchRefs(dest, src string, refspecs []string) error {
	args := []string{"-c", "submodule.recurse=false", "-c", "fetch.recurseSubmodules=false",
		"fetch", "-q", "--update-shallow", "--no-tags", "--no-recurse-submodules", src}
	args = append(args, refspecs...)
	return gitRunIsolated(dest, "", args...)
}

// omitCaseConflicts drops refs that cannot sit beside kept on a
// case-insensitive filesystem. The first spelling wins.
func omitCaseConflicts(kept, refs []string) []string {
	have := append([]string{}, kept...)
	var out []string
	for _, ref := range refs {
		if refConflicts(ref, have) {
			log.Printf("skip %s: case conflict", ref)
			continue
		}
		have = append(have, ref)
		out = append(out, ref)
	}
	return out
}

func refConflicts(ref string, have []string) bool {
	for _, k := range have {
		if refsCaseConflict(ref, k) {
			return true
		}
	}
	return false
}

func refsCaseConflict(a, b string) bool {
	a = strings.ToLower(a)
	b = strings.ToLower(b)
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func caseConflictFetch(err error) bool {
	return err != nil && strings.Contains(err.Error(), "only differ in casing")
}

func dropRepoMeta(dest string) {
	os.RemoveAll(filepath.Join(dest, ".git", "logs"))
	os.Remove(filepath.Join(dest, ".git", "FETCH_HEAD"))
	os.Remove(filepath.Join(dest, ".git", "ORIG_HEAD"))
}

// mergedTags lists tags whose commits are ancestors of sha, including sha.
// src is either a work tree or a git directory.
func mergedTags(src, sha string) ([]string, error) {
	out, err := gitOutputAtRepo(src, "for-each-ref", "--merged", sha, "--format=%(refname)", "refs/tags")
	if err != nil {
		return nil, err
	}
	var tags []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "refs/tags/") {
			tags = append(tags, line)
		}
	}
	sort.Strings(tags)
	return tags, nil
}

func writeRepoConfig(path, worktree, origin string, subs []packedSub) error {
	var b strings.Builder
	b.WriteString("[core]\n")
	b.WriteString("\trepositoryformatversion = 0\n")
	// git archive applies tar.umask (default 0002), so extracted files are
	// 0664/0775 while the index still records 0644/0755.
	b.WriteString("\tfilemode = false\n")
	b.WriteString("\tbare = false\n")
	b.WriteString("\tlogallrefupdates = true\n")
	if worktree != "" {
		fmt.Fprintf(&b, "\tworktree = %s\n", configValue(worktree))
	}
	if origin != "" {
		b.WriteString("[remote \"origin\"]\n")
		fmt.Fprintf(&b, "\turl = %s\n", configValue(origin))
		b.WriteString("\tfetch = +refs/heads/*:refs/remotes/origin/*\n")
	}
	sorted := append([]packedSub(nil), subs...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].name < sorted[j].name })
	for _, s := range sorted {
		fmt.Fprintf(&b, "[submodule %s]\n", quoteSubsection(s.name))
		if s.url != "" {
			fmt.Fprintf(&b, "\turl = %s\n", configValue(s.url))
		}
		b.WriteString("\tactive = true\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0644)
}

func quoteSubsection(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}

func configValue(s string) string {
	if s == "" || strings.ContainsAny(s, " \t#;\"'\\") || strings.Contains(s, "\n") {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
	}
	return s
}

func archiveRel(base, target string) (string, error) {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

func commitTime(workTree, gitDir, rev string) time.Time {
	s, err := gitOutputIsolated(workTree, gitDir, "log", "-1", "--format=%ct", rev)
	if err != nil {
		return time.Unix(0, 0)
	}
	sec, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return time.Unix(0, 0)
	}
	return time.Unix(sec, 0)
}

func addTreeToTar(tw *tar.Writer, src, prefix string, mod time.Time) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		name := prefix
		if rel != "." {
			name = prefix + "/" + filepath.ToSlash(rel)
		}
		mode := info.Mode()
		switch {
		case mode.IsDir():
			return writeTarHeader(tw, tarEntry(name+"/", 0755, mod, 0, tar.TypeDir))
		case mode&os.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			hdr := tarEntry(name, int64(mode.Perm()), mod, 0, tar.TypeSymlink)
			hdr.Linkname = target
			return writeTarHeader(tw, hdr)
		case mode.IsRegular():
			hdr := tarEntry(name, int64(mode.Perm()), mod, info.Size(), tar.TypeReg)
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			if err := writeTarHeader(tw, hdr); err != nil {
				return err
			}
			_, err = io.Copy(tw, f)
			return err
		default:
			return nil
		}
	})
}

func writeTarBytes(tw *tar.Writer, name string, mode int64, mod time.Time, body []byte) error {
	hdr := tarEntry(name, mode, mod, int64(len(body)), tar.TypeReg)
	if err := writeTarHeader(tw, hdr); err != nil {
		return err
	}
	_, err := tw.Write(body)
	return err
}

func tarEntry(name string, mode int64, mod time.Time, size int64, typeflag byte) *tar.Header {
	return &tar.Header{
		Name:     name,
		Mode:     mode,
		Uid:      0,
		Gid:      0,
		Uname:    "root",
		Gname:    "root",
		ModTime:  mod,
		Size:     size,
		Typeflag: typeflag,
	}
}

func writeTarHeader(tw *tar.Writer, hdr *tar.Header) error {
	return tw.WriteHeader(hdr)
}

// fetchSubmodule clones path at the commit the superproject records.
// --checkout overrides update=none. Children are fetched later, when their
// own gitlinks are packed, so one unreachable submodule does not abort the rest.
func fetchSubmodule(workTree, gitDir, path string) error {
	dir := workTree
	if dir == "" {
		var err error
		dir, err = gitOutputOpt("", gitDir, "rev-parse", "--show-toplevel")
		if err != nil {
			return err
		}
	}
	cmd := exec.Command("git", "-C", dir, "-c", "submodule.recurse=false",
		"submodule", "update", "--init", "--checkout", "--depth", "1", "--", path)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("fetch: %w", err)
	}
	return nil
}

func submoduleGitDir(workTree, gitDir, name string) (string, error) {
	out, err := gitOutputOpt(workTree, gitDir, "rev-parse", "--path-format=absolute", "--git-path", "modules/"+name)
	if err == nil {
		return out, nil
	}
	out, err = gitOutputOpt(workTree, gitDir, "rev-parse", "--git-path", "modules/"+name)
	if err != nil {
		return "", err
	}
	if filepath.IsAbs(out) {
		return out, nil
	}
	base := workTree
	if base == "" {
		var cwdErr error
		base, cwdErr = os.Getwd()
		if cwdErr != nil {
			return "", cwdErr
		}
	}
	return filepath.Join(base, out), nil
}

func bzip2File(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	cmd := exec.Command("bzip2", "-c")
	cmd.Stdin = in
	cmd.Stdout = out
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("bzip2: %w", err)
	}
	return nil
}

func isolatedGitEnv() []string {
	env := make([]string, 0, len(os.Environ())+8)
	for _, e := range os.Environ() {
		k, _, ok := strings.Cut(e, "=")
		if !ok || strings.HasPrefix(k, "GIT_") {
			continue
		}
		env = append(env, e)
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL="+os.DevNull,
		"GIT_CONFIG_SYSTEM="+os.DevNull,
		"GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=init.defaultBranch",
		"GIT_CONFIG_VALUE_0=main",
		"GIT_CONFIG_KEY_1=advice.defaultBranchName",
		"GIT_CONFIG_VALUE_1=false",
	)
}

func gitRunIsolated(workTree, gitDir string, args ...string) error {
	cmd := gitCmd(workTree, gitDir, args...)
	cmd.Env = isolatedGitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			return err
		}
		return fmt.Errorf("%s", msg)
	}
	return nil
}

func gitOutputIsolated(workTree, gitDir string, args ...string) (string, error) {
	cmd := gitCmd(workTree, gitDir, args...)
	cmd.Env = isolatedGitEnv()
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// gitOutputAtRepo runs git against a work tree or a bare git directory.
func gitOutputAtRepo(repo string, args ...string) (string, error) {
	if st, err := os.Stat(filepath.Join(repo, "HEAD")); err == nil && !st.IsDir() {
		return gitOutputIsolated("", repo, args...)
	}
	return gitOutputIsolated(repo, "", args...)
}

func gitCmd(workTree, gitDir string, args ...string) *exec.Cmd {
	full := make([]string, 0, len(args)+4)
	if gitDir != "" {
		full = append(full, "--git-dir", gitDir)
	}
	if workTree != "" {
		full = append(full, "-C", workTree)
	}
	full = append(full, args...)
	return exec.Command("git", full...)
}

func gitOutputOpt(workTree, gitDir string, args ...string) (string, error) {
	out, err := gitOutputBytes(workTree, gitDir, args...)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func gitOutputBytes(workTree, gitDir string, args ...string) ([]byte, error) {
	cmd := gitCmd(workTree, gitDir, args...)
	return cmd.Output()
}

func gitOutput(dir string, args ...string) (string, error) {
	return gitOutputOpt(dir, "", args...)
}

func prepareStage(pkgPath, meta, name, version, sourceTar, releaseSuffix string) (topdir, script string, cleanup func(), err error) {
	work, err := os.MkdirTemp("", "sfosbuild-")
	if err != nil {
		return "", "", nil, err
	}
	cleanup = func() {
		if os.Getenv("SFOSBUILD_KEEP") != "" {
			log.Printf("keeping %s", work)
			return
		}
		os.RemoveAll(work)
	}
	topdir = filepath.Join(work, "rpmbuild")
	for _, d := range []string{"SPECS", "SOURCES", "BUILD", "RPMS", "SRPMS"} {
		if err := os.MkdirAll(filepath.Join(topdir, d), 0755); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}

	patched := patchVersion(meta, version)
	if releaseSuffix != "" {
		patched, err = patchRelease(patched, releaseSuffix)
		if err != nil {
			cleanup()
			return "", "", nil, err
		}
	}
	if sourceTar != "" {
		rewritten := patchSourceArchive(patched)
		if rewritten != patched {
			log.Printf("Source0 archive set to .tar.bz2")
		}
		patched = rewritten
	}
	// specify records the yaml and rpmlintrc as Source100 and Source101.
	// A spec keeps those tags after the files are gone. Drop them before
	// rpmbuild looks the names up.
	patched = omitMissingSpectacleSources(patched, filepath.Dir(pkgPath), name, version)
	if strings.HasSuffix(pkgPath, ".yaml") {
		if err := os.MkdirAll(filepath.Join(topdir, "rpm"), 0755); err != nil {
			cleanup()
			return "", "", nil, err
		}
		yamlName := name + ".yaml"
		if err := os.WriteFile(filepath.Join(topdir, "rpm", yamlName), []byte(patched), 0644); err != nil {
			cleanup()
			return "", "", nil, err
		}
	} else {
		if err := os.WriteFile(filepath.Join(topdir, "SPECS", name+".spec"), []byte(patched), 0644); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}

	scriptBytes, err := embedded.ReadFile("rpmbuild.sh")
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	script = filepath.Join(work, "rpmbuild.sh")
	if err := os.WriteFile(script, scriptBytes, 0755); err != nil {
		cleanup()
		return "", "", nil, err
	}
	if sourceTar != "" {
		dst := filepath.Join(topdir, "SOURCES", filepath.Base(sourceTar))
		if err := cp(sourceTar, dst); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}
	if err := stageDeclaredSources(filepath.Dir(pkgPath), topdir, patched, name, version); err != nil {
		cleanup()
		return "", "", nil, err
	}
	// specify adds Source100: %{name}.yaml. rpmbuild -ba reads it from
	// _sourcedir, which is SOURCES. The file specify itself reads is the
	// patched copy under rpm/. Write that same text after declared sources
	// so a Sources entry of the same name cannot replace it.
	if strings.HasSuffix(pkgPath, ".yaml") {
		if err := os.WriteFile(filepath.Join(topdir, "SOURCES", name+".yaml"), []byte(patched), 0644); err != nil {
			cleanup()
			return "", "", nil, err
		}
	}
	return topdir, script, cleanup, nil
}

// sourceTag matches spec lines such as "Source1: enable_decoders" and "Patch0: foo.patch".
var sourceTag = regexp.MustCompile(`(?i)^(source|patch)[0-9]*\s*:\s*(\S+)`)

// declaredSources lists Source and Patch files named by a spec or spectacle yaml.
// The %{name}-%{version} package tarball is not included, whatever compression
// the spec names. build writes that archive as .tar.bz2; in-place leaves the
// spec's original Source0 name in place.
func declaredSources(meta, name, version string) []string {
	var out []string
	seen := map[string]bool{}
	section := ""
	add := func(raw string) {
		base := sourceFileName(raw, name, version)
		if base == "" || isPackageArchive(base, name, version) || seen[base] {
			return
		}
		seen[base] = true
		out = append(out, base)
	}
	for _, line := range strings.Split(meta, "\n") {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			if trim == "" {
				section = ""
			}
			continue
		}
		if m := sourceTag.FindStringSubmatch(trim); m != nil {
			section = ""
			add(m[2])
			continue
		}
		key := strings.TrimSuffix(trim, ":")
		if !strings.ContainsAny(key, " \t") && (strings.EqualFold(key, "sources") || strings.EqualFold(key, "patches")) {
			section = strings.ToLower(key)
			continue
		}
		if section != "" && strings.HasPrefix(trim, "-") {
			item := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trim, "-")), `"'`)
			if item != "" && !strings.ContainsAny(item, " \t") {
				add(item)
			}
			continue
		}
		section = ""
	}
	return out
}

// isPackageArchive reports whether base is the %{name}-%{version} tarball
// named by Source0. Compression may be .tar.bz2 or any suffix rewriteArchiveSuffix
// knows, including the .tar.gz this spec still uses before a git-archive build.
func isPackageArchive(base, name, version string) bool {
	prefix := name + "-" + version
	if base == prefix+".tar.bz2" {
		return true
	}
	if !strings.HasPrefix(base, prefix) {
		return false
	}
	suf := base[len(prefix):]
	for _, a := range archiveSuffixes {
		if strings.EqualFold(suf, a) {
			return true
		}
	}
	return false
}

func sourceFileName(raw, name, version string) string {
	raw = strings.Trim(strings.TrimSpace(raw), `"'`)
	if raw == "" || strings.Contains(raw, "://") {
		return ""
	}
	expanded := strings.NewReplacer("%{name}", name, "%{version}", version).Replace(raw)
	return filepath.Base(expanded)
}

// omitMissingSpectacleSources drops Source and Patch entries that name the
// spectacle yaml or rpmlintrc when that file is not next to the spec.
// specify adds them as Source100 and Source101. They are not build inputs.
func omitMissingSpectacleSources(meta, specDir, name, version string) string {
	lines := strings.Split(meta, "\n")
	out := make([]string, 0, len(lines))
	section := ""
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "#") {
			if trim == "" {
				section = ""
			}
			out = append(out, line)
			continue
		}
		if m := sourceTag.FindStringSubmatch(trim); m != nil {
			section = ""
			if omitSpectacleFile(specDir, m[2], name, version) {
				continue
			}
			out = append(out, line)
			continue
		}
		key := strings.TrimSuffix(trim, ":")
		if !strings.ContainsAny(key, " \t") && (strings.EqualFold(key, "sources") || strings.EqualFold(key, "patches")) {
			section = strings.ToLower(key)
			out = append(out, line)
			continue
		}
		if section != "" && strings.HasPrefix(trim, "-") {
			item := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trim, "-")), `"'`)
			if item != "" && !strings.ContainsAny(item, " \t") && omitSpectacleFile(specDir, item, name, version) {
				continue
			}
			out = append(out, line)
			continue
		}
		section = ""
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// omitSpectacleFile reports whether raw names the package yaml or rpmlintrc
// and that file is not next to the spec. A present file is kept and staged.
func omitSpectacleFile(specDir, raw, name, version string) bool {
	base := sourceFileName(raw, name, version)
	if base != name+".yaml" && base != name+"-rpmlintrc" {
		return false
	}
	st, err := os.Stat(filepath.Join(specDir, base))
	if err == nil && !st.IsDir() {
		return false
	}
	log.Printf("source %s omitted", base)
	return true
}

// stageDeclaredSources copies Source and Patch files that live next to the spec
// into SOURCES. The git archive is already Source0. Other project files stay out.
func stageDeclaredSources(specDir, topdir, meta, name, version string) error {
	for _, base := range declaredSources(meta, name, version) {
		src := filepath.Join(specDir, base)
		st, err := os.Stat(src)
		if err != nil || st.IsDir() {
			return fmt.Errorf("source %s is not next to the spec", base)
		}
		if err := cp(src, filepath.Join(topdir, "SOURCES", base)); err != nil {
			return err
		}
		log.Printf("source %s", base)
	}
	return nil
}

func ensureImage(cfg *config, arch string) error {
	tag := imageTag(cfg.ImagePrefix, cfg.Root, cfg.Version, arch)
	hash := imageScriptsHash(cfg.Root)
	if !cfg.Rebuild && imageExists(tag) && imageHash(tag) == hash {
		log.Printf("image %s", tag)
		return nil
	}
	if imageExists(tag) && !cfg.Rebuild {
		log.Printf("image definition changed; rebuilding %s", tag)
	}
	return buildImage(tag, cfg.Version, arch, cfg.Root, hash)
}

func imageID(tag string) (string, error) {
	out, err := exec.Command("docker", "image", "inspect", "-f", "{{.Id}}", tag).Output()
	if err != nil {
		return "", fmt.Errorf("image %s: %w", tag, err)
	}
	return strings.TrimSpace(string(out)), nil
}

func imageExists(tag string) bool {
	cmd := exec.Command("docker", "image", "inspect", tag)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run() == nil
}

func imageHash(tag string) string {
	out, err := exec.Command("docker", "image", "inspect",
		"-f", `{{index .Config.Labels "sfosbuild.image-hash"}}`, tag).Output()
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	if s == "<no value>" {
		return ""
	}
	return s
}

func buildImage(tag, version, arch, root, hash string) error {
	platform := archPlatform[arch]
	ctx, err := os.MkdirTemp("", "sfosbuild-img-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(ctx)
	scripts := imageScriptPaths(root)
	for _, f := range []string{"bootstrap.sh", "prepare.sh"} {
		data, err := embedded.ReadFile(f)
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(ctx, f), data, 0644); err != nil {
			return err
		}
	}
	dockerfile, err := embedded.ReadFile("Dockerfile")
	if err != nil {
		return err
	}
	if !strings.Contains(string(dockerfile), imageHooksMarker) {
		return fmt.Errorf("Dockerfile missing %q marker", strings.TrimSpace(imageHooksMarker))
	}
	dockerfile = []byte(strings.Replace(string(dockerfile), imageHooksMarker, imageHooksDockerfile(scripts), 1))
	if err := os.WriteFile(filepath.Join(ctx, "Dockerfile"), dockerfile, 0644); err != nil {
		return err
	}
	scriptDir := filepath.Join(ctx, "image-scripts")
	if err := os.MkdirAll(scriptDir, 0755); err != nil {
		return err
	}
	for _, s := range scripts {
		if err := cp(s, filepath.Join(scriptDir, filepath.Base(s))); err != nil {
			return err
		}
	}
	log.Printf("building %s (release repos)", tag)
	args := dockerBuildArgs(tag, ctx, version, arch, platform, hash)
	return runCmd(dockerCmd(args...))
}

func dockerBuildArgs(tag, context, version, arch, platform, hash string) []string {
	return []string{
		"build",
		"--platform", platform,
		"--build-arg", "SFOS_VERSION=" + version,
		"--build-arg", "SFOS_ARCH=" + arch,
		"--build-arg", "SFOS_PLATFORM=" + platform,
		"--build-arg", "SFOSBUILD_IMAGE_HASH=" + hash,
		"-t", tag,
		context,
	}
}

func ensureBuildDepsImage(cfg *config, arch, pkgPath, meta, name, version string) (string, error) {
	base := imageTag(cfg.ImagePrefix, cfg.Root, cfg.Version, arch)
	baseID, err := imageID(base)
	if err != nil {
		return "", err
	}
	depsHash := buildDepsHash(meta, version, baseID)
	tag := imageBuildTag(cfg.ImagePrefix, cfg.Root, cfg.Version, arch, depsHash)
	if !cfg.Rebuild && imageExists(tag) && imageBuildDepsHash(tag) == depsHash {
		log.Printf("image %s", tag)
		return tag, nil
	}
	if imageExists(tag) && !cfg.Rebuild {
		log.Printf("build requires changed; rebuilding %s", tag)
	}
	if err := buildDepsImage(tag, base, arch, pkgPath, meta, version, depsHash); err != nil {
		return "", err
	}
	return tag, nil
}

func imageBuildDepsHash(tag string) string {
	out, err := exec.Command("docker", "image", "inspect",
		"-f", `{{index .Config.Labels "sfosbuild.build-deps-hash"}}`, tag).Output()
	if err != nil {
		return ""
	}
	s := strings.TrimSpace(string(out))
	if s == "<no value>" {
		return ""
	}
	return s
}

func buildDepsImage(tag, base, arch, pkgPath, meta, version, depsHash string) error {
	ctx, err := os.MkdirTemp("", "sfosbuild-deps-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(ctx)

	scriptBytes, err := embedded.ReadFile("install-builddeps.sh")
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(ctx, "install-builddeps.sh"), scriptBytes, 0644); err != nil {
		return err
	}
	pkgName := filepath.Base(pkgPath)
	if err := os.WriteFile(filepath.Join(ctx, pkgName), []byte(patchVersion(meta, version)), 0644); err != nil {
		return err
	}
	dockerfile := fmt.Sprintf(`FROM %s
ARG SFOSBUILD_DEPS_HASH=
COPY install-builddeps.sh /usr/bin/sfos-install-builddeps.sh
COPY %s /tmp/sfosbuild/%s
RUN echo "sfosbuild: installing build requires" && sh /usr/bin/sfos-install-builddeps.sh /tmp/sfosbuild/%s
LABEL sfosbuild.build-deps-hash=${SFOSBUILD_DEPS_HASH}
`, base, pkgName, pkgName, pkgName)
	if err := os.WriteFile(filepath.Join(ctx, "Dockerfile"), []byte(dockerfile), 0644); err != nil {
		return err
	}

	platform := archPlatform[arch]
	log.Printf("building %s (build requires)", tag)
	args := []string{
		"build",
		"--platform", platform,
		"--build-arg", "SFOSBUILD_DEPS_HASH=" + depsHash,
		"-t", tag,
		ctx,
	}
	return runCmd(dockerCmd(args...))
}

func buildArch(cfg *config, arch, pkgPath, meta, name, version, out, sourceTar, releaseSuffix string) error {
	topdir, script, cleanup, err := prepareStage(pkgPath, meta, name, version, sourceTar, releaseSuffix)
	if err != nil {
		return err
	}
	defer cleanup()
	if err := ensureImage(cfg, arch); err != nil {
		return err
	}
	tag, err := ensureBuildDepsImage(cfg, arch, pkgPath, meta, name, version)
	if err != nil {
		return err
	}
	merRoot, err := ensureMerRoot(cfg.Version, arch)
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	if err := prepareHostMounts(home); err != nil {
		return err
	}
	asUserScript, cleanupUser, err := prepareUserScript(cfg.User)
	if err != nil {
		return err
	}
	defer cleanupUser()
	args := dockerRunArgs(tag, archPlatform[arch], arch, cfg.Project, topdir, script, merRoot, home, asUserScript, cfg.InPlace, cfg.Source, cfg.Network)
	if err := runCmd(dockerCmd(args...)); err != nil {
		return fmt.Errorf("docker run: %w", err)
	}
	return publishRPMs(topdir, out, cfg.Source)
}

// publishRPMs copies built RPMs from the staging topdir onto the host output
// directory. rpmbuild writes them on the /rpmbuild bind mount, under
// RPMS/<arch>/; the output directory is flat, which is what deploy scans.
// Source RPMs are included only when the build asked for them.
func publishRPMs(topdir, out string, source bool) error {
	if err := os.MkdirAll(out, 0755); err != nil {
		return err
	}
	dirs := []string{filepath.Join(topdir, "RPMS")}
	if source {
		dirs = append(dirs, filepath.Join(topdir, "SRPMS"))
	}
	n := 0
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() || !strings.HasSuffix(d.Name(), ".rpm") {
				return nil
			}
			if err := cp(path, filepath.Join(out, d.Name())); err != nil {
				return err
			}
			log.Printf("rpm %s", d.Name())
			n++
			return nil
		})
		if err != nil {
			return err
		}
	}
	if n == 0 {
		return fmt.Errorf("no rpms in %s", topdir)
	}
	return nil
}

func dockerRunArgs(tag, platform, arch, project, topdir, script, merRoot, home, asUserScript string, inPlace, source, network bool) []string {
	workdir := "/rpmbuild"
	args := []string{
		"run", "--rm",
	}
	if !network {
		args = append(args, "--network", "none")
	}
	args = append(args,
		"--label", dockerRunLabel,
		"--platform", platform,
		"-e", "SFOS_ARCH="+arch,
		"-e", "HOST_UID="+strconv.Itoa(os.Getuid()),
		"-e", "HOST_GID="+strconv.Itoa(os.Getgid()),
	)
	args = append(args, commonMountArgs(home)...)
	if inPlace {
		workdir = "/build"
		args = append(args,
			"-e", "SFOS_INPLACE=1",
			"-v", project+":/build",
		)
	}
	if source {
		args = append(args, "-e", "SFOS_SOURCE=1")
	}
	args = append(args,
		"-v", topdir+":/rpmbuild",
		"-w", workdir,
		"-v", script+":/usr/bin/sfos-rpmbuild.sh:ro",
		"-v", merRoot+":/root",
	)
	if v := os.Getenv("CERTS_VERSION"); v != "" {
		args = append(args, "-e", "CERTS_VERSION="+v)
	}
	args = append(args, asUserDockerArgs(home, asUserScript)...)
	args = append(args, tag)
	return append(args, commandWithUser(asUserScript, []string{"sh", "/usr/bin/sfos-rpmbuild.sh"})...)
}

func simplybsCache(home string) string {
	return filepath.Join(home, ".cache", "simplybs")
}

func commonMountArgs(home string) []string {
	cache := simplybsCache(home)
	return []string{
		"-v", cache + ":" + cache,
	}
}

func prepareHostMounts(home string) error {
	return os.MkdirAll(simplybsCache(home), 0755)
}

func asUserDockerArgs(home, script string) []string {
	if script == "" {
		return nil
	}
	return []string{
		"-e", "HOST_UID=" + strconv.Itoa(os.Getuid()),
		"-e", "HOST_GID=" + strconv.Itoa(os.Getgid()),
		"-e", "HOST_USER=" + hostUserName(),
		"-e", "HOST_HOME=" + home,
		"-v", script + ":/usr/bin/sfos-asuser.sh:ro",
	}
}

func commandWithUser(script string, cmd []string) []string {
	if script == "" {
		return cmd
	}
	return append([]string{"sh", "/usr/bin/sfos-asuser.sh"}, cmd...)
}

func prepareUserScript(asUser bool) (string, func(), error) {
	if !asUser {
		return "", func() {}, nil
	}
	return writeEmbeddedScript("asuser.sh")
}

func writeEmbeddedScript(name string) (string, func(), error) {
	dir, err := os.MkdirTemp("", "sfosbuild-script-")
	if err != nil {
		return "", nil, err
	}
	cleanup := func() { os.RemoveAll(dir) }
	data, err := embedded.ReadFile(name)
	if err != nil {
		cleanup()
		return "", nil, err
	}
	path := filepath.Join(dir, filepath.Base(name))
	if err := os.WriteFile(path, data, 0755); err != nil {
		cleanup()
		return "", nil, err
	}
	return path, cleanup, nil
}

func hostUserName() string {
	u, err := user.Current()
	if err != nil || !validAccountName(u.Username) {
		return "sfosbuild"
	}
	return u.Username
}

func validAccountName(name string) bool {
	if name == "" || len(name) > 32 {
		return false
	}
	for i, c := range name {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c == '_':
		case i > 0 && (c >= '0' && c <= '9' || c == '-' || c == '.'):
		default:
			return false
		}
	}
	return true
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func cacheDir() string {
	if v := os.Getenv("XDG_CACHE_HOME"); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".", ".cache")
	}
	return filepath.Join(home, ".cache")
}

func merRootDir(version, arch string) string {
	return filepath.Join(cacheDir(), "sfosbuild", version, arch, "m_root")
}

func ensureMerRoot(version, arch string) (string, error) {
	dir := merRootDir(version, arch)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", err
	}
	return dir, nil
}

func remoteArch(userHost string) (string, error) {
	out, err := exec.Command("ssh", userHost, "uname -m").Output()
	if err != nil {
		return "", err
	}
	return normalizeArch(strings.TrimSpace(string(out)))
}

func validOSVersion(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	for _, p := range parts {
		if p == "" {
			return false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return false
			}
		}
	}
	return true
}

func versionFromProbe(override, osRelease string) string {
	if v := strings.TrimSpace(override); validOSVersion(v) {
		return v
	}
	return osReleaseField(osRelease, "VERSION_ID")
}

func remoteVersion(userHost string) (string, error) {
	override, _ := exec.Command("ssh", userHost, `cat "$HOME/.sfosbuild-os-version"`).Output()
	if v := versionFromProbe(string(override), ""); v != "" {
		return v, nil
	}
	out, err := exec.Command("ssh", userHost, "cat", "/etc/os-release").Output()
	if err != nil {
		return "", err
	}
	v := versionFromProbe("", string(out))
	if v == "" {
		return "", fmt.Errorf("no VERSION_ID in /etc/os-release")
	}
	return v, nil
}

// parseRPMFilename splits an rpmbuild filename, N-V-R.A.rpm. Name may contain hyphens.
func parseRPMFilename(filename string) (name, version, release, arch string, ok bool) {
	base := strings.TrimSuffix(filename, ".rpm")
	if base == filename || base == "" {
		return
	}
	dot := strings.LastIndex(base, ".")
	if dot <= 0 {
		return
	}
	arch = base[dot+1:]
	nvr := base[:dot]
	relDash := strings.LastIndex(nvr, "-")
	if relDash <= 0 {
		return
	}
	release = nvr[relDash+1:]
	nv := nvr[:relDash]
	verDash := strings.LastIndex(nv, "-")
	if verDash <= 0 {
		return
	}
	version = nv[verDash+1:]
	name = nv[:verDash]
	ok = name != "" && version != "" && release != "" && arch != ""
	return
}

type rpmFile struct {
	path    string
	name    string
	release string
	arch    string
	mod     time.Time
}

// findDeployRPMs returns the RPMs this build produced for arch: the spec
// package, its subpackages, and noarch packages of the same version.
// Other architectures and older releases left in the output directory are
// skipped. The main package is first so subpackages can depend on it.
func findDeployRPMs(dir, pkgName, version, arch string) ([]string, error) {
	if pkgName == "" {
		return nil, fmt.Errorf("empty package name")
	}
	if version == "" {
		return nil, fmt.Errorf("empty version")
	}
	if arch == "" {
		return nil, fmt.Errorf("empty arch")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var matched []rpmFile
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name, ver, rel, rpmArch, ok := parseRPMFilename(e.Name())
		if !ok || ver != version {
			continue
		}
		if name != pkgName && !strings.HasPrefix(name, pkgName+"-") {
			continue
		}
		if rpmArch != arch && rpmArch != "noarch" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return nil, err
		}
		matched = append(matched, rpmFile{
			path:    filepath.Join(dir, e.Name()),
			name:    name,
			release: rel,
			arch:    rpmArch,
			mod:     info.ModTime(),
		})
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf("no rpms for %s-%s (%s) in %s", pkgName, version, arch, dir)
	}
	newest := matched[0]
	for _, f := range matched[1:] {
		if f.mod.After(newest.mod) {
			newest = f
		}
	}
	hasArch := map[string]bool{}
	for _, f := range matched {
		if f.release == newest.release && f.arch == arch {
			hasArch[f.name] = true
		}
	}
	var chosen []rpmFile
	for _, f := range matched {
		if f.release != newest.release {
			continue
		}
		if f.arch == "noarch" && hasArch[f.name] {
			continue
		}
		chosen = append(chosen, f)
	}
	sort.Slice(chosen, func(i, j int) bool {
		ri, rj := deployRank(pkgName, arch, chosen[i]), deployRank(pkgName, arch, chosen[j])
		if ri != rj {
			return ri < rj
		}
		return chosen[i].path < chosen[j].path
	})
	out := make([]string, len(chosen))
	for i, f := range chosen {
		out[i] = f.path
	}
	return out, nil
}

func deployRank(pkgName, arch string, f rpmFile) int {
	switch {
	case f.name == pkgName && f.arch == arch:
		return 0
	case f.name == pkgName:
		return 1
	case strings.HasSuffix(f.name, "-debuginfo"), strings.HasSuffix(f.name, "-debugsource"):
		return 3
	default:
		return 2
	}
}

func installRPM(userHost, rpmPath string) error {
	base := filepath.Base(rpmPath)
	remote := "RPMS/" + base
	log.Printf("copying %s to %s:%s", base, userHost, remote)
	mkdir := exec.Command("ssh", userHost, "mkdir", "-p", "RPMS")
	if err := runCmd(mkdir); err != nil {
		return fmt.Errorf("mkdir: %w", err)
	}
	scp := exec.Command("scp", rpmPath, userHost+":"+remote)
	if err := runCmd(scp); err != nil {
		return fmt.Errorf("scp: %w", err)
	}
	log.Printf("installing on %s (confirm on device)", userHost)
	var install *exec.Cmd
	check := exec.Command("ssh", userHost, "command", "-v", "sdk-deploy-rpm")
	check.Stderr = io.Discard
	if check.Run() == nil {
		install = exec.Command("ssh", "-t", userHost, "sdk-deploy-rpm", remote)
	} else {
		install = exec.Command("ssh", "-t", userHost, "pkcon", "--plain", "--noninteractive", "install-local", remote)
	}
	install.Stdin = os.Stdin
	if err := runCmd(install); err != nil {
		return fmt.Errorf("install: %w", err)
	}
	rm := exec.Command("ssh", userHost, "rm", "-f", remote)
	rm.Run()
	return nil
}

func dockerCmd(args ...string) *exec.Cmd {
	cmd := exec.Command("docker", args...)
	cmd.Env = append(os.Environ(), "DOCKER_BUILDKIT=1")
	return cmd
}

func runCmd(cmd *exec.Cmd) error {
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := cmd.Start(); err != nil {
		return err
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	select {
	case err := <-waitCh:
		return err
	case <-ctx.Done():
		killSfosbuildDocker()
		if cmd.Process != nil {
			cmd.Process.Kill()
		}
		<-waitCh
		return fmt.Errorf("interrupted")
	}
}

func killSfosbuildDocker() {
	out, err := exec.Command("docker", "ps", "-q", "--filter", "label="+dockerRunLabel).Output()
	if err != nil {
		return
	}
	ids := strings.Fields(strings.TrimSpace(string(out)))
	if len(ids) == 0 {
		return
	}
	exec.Command("docker", append([]string{"kill"}, ids...)...).Run()
}
