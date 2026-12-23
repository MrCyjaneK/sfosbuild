package main

import (
	"archive/tar"
	"bytes"
	"compress/bzip2"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNormalizeArch(t *testing.T) {
	cases := map[string]string{
		"aarch64": "aarch64",
		"arm64":   "aarch64",
		"armv7a":  "armv7hl",
		"armv7l":  "armv7hl",
		"armv7hl": "armv7hl",
		"armv7":   "armv7hl",
		"i486":    "i486",
		"i386":    "i486",
		"386":     "i486",
	}
	for in, want := range cases {
		got, err := normalizeArch(in)
		if err != nil || got != want {
			t.Errorf("normalizeArch(%q)=%q,%v want %q", in, got, err, want)
		}
	}
	if _, err := normalizeArch("riscv64"); err == nil {
		t.Fatal("expected error for riscv64")
	}
}

func TestParseArches(t *testing.T) {
	got, err := parseArches("all")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "aarch64,armv7hl,i486" {
		t.Fatalf("all: %v", got)
	}
	got, err = parseArches("aarch64, armv7a,i486")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "aarch64,armv7hl,i486" {
		t.Fatalf("list: %v", got)
	}
	got, err = parseArches("i486,i386")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "i486" {
		t.Fatalf("dedup: %v", got)
	}
}

func TestParseArgs(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "rpm", "app.yaml")
	if err := os.MkdirAll(filepath.Dir(yamlPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yamlPath, []byte("Name: app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseArgs([]string{"5.1.0.11", "armv7a", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != "5.1.0.11" || cfg.Arches[0] != "armv7hl" {
		t.Fatalf("%+v", cfg)
	}
	if cfg.Stamp {
		t.Fatal("stamp should default off")
	}
	if cfg.Project != dir || cfg.Pkg != yamlPath {
		t.Fatalf("project %s pkg %s", cfg.Project, cfg.Pkg)
	}
	if cfg.Output != filepath.Join(dir, "rpms") {
		t.Fatalf("output %s", cfg.Output)
	}

	rootYAML := filepath.Join(dir, "app.yaml")
	if err := os.WriteFile(rootYAML, []byte("Name: app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err = parseArgs([]string{"5.1.0.11", "aarch64", rootYAML})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Project != dir || cfg.Pkg != rootYAML {
		t.Fatalf("root yaml project %s pkg %s", cfg.Project, cfg.Pkg)
	}

	cfg, err = parseArgs([]string{"-o", "/tmp/rpms", "--rebuild", "5.1.0.11", "aarch64,i486", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Rebuild || cfg.Output != "/tmp/rpms" || len(cfg.Arches) != 2 {
		t.Fatalf("%+v", cfg)
	}

	cfg, err = parseArgs([]string{"--in-place", "--source", "5.1.0.11", "aarch64", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.InPlace || !cfg.Source {
		t.Fatal("expected in-place and source")
	}

	cfg, err = parseArgs([]string{"--network", "5.1.0.11", "aarch64", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Network {
		t.Fatal("expected network")
	}
	if cfg.User {
		t.Fatal("user should default off")
	}

	cfg, err = parseArgs([]string{"--user", "--network", "5.1.0.11", "aarch64", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.User || !cfg.Network {
		t.Fatal("expected user and network")
	}

	cfg, err = parseArgs([]string{"--stamp", "5.1.0.11", "aarch64", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Stamp {
		t.Fatal("expected stamp")
	}

	cfg, err = parseArgs([]string{"--help"})
	if err != nil || cfg != nil {
		t.Fatalf("help: %v %v", cfg, err)
	}
	if _, err := parseArgs([]string{"5.1.0.11", "aarch64"}); err == nil {
		t.Fatal("expected missing yaml")
	}
	if _, err := parseArgs([]string{"5.1.0.11", "aarch64", dir}); err == nil {
		t.Fatal("expected a directory to fail")
	}
	notes := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(notes, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := parseArgs([]string{"5.1.0.11", "aarch64", notes}); err == nil {
		t.Fatal("expected a non-yaml file to fail")
	}
	if _, err := parseArgs([]string{"--nope", "5.1.0.11", "all", yamlPath}); err == nil {
		t.Fatal("expected unknown flag")
	}
}

func TestSpecFieldAndPatch(t *testing.T) {
	yaml := `Name: reversegearhead
Version: 0.0.0.2022.aacs
Sources:
- '%{name}-%{version}.tar.bz2'
`
	s := yaml
	if got := specField(s, "Name"); got != "reversegearhead" {
		t.Fatalf("Name=%q", got)
	}
	if got := specField(s, "Version"); got != "0.0.0.2022.aacs" {
		t.Fatalf("Version=%q", got)
	}
	if got := specField("Release: 92 # do not bump it.\n", "Release"); got != "92" {
		t.Fatalf("Release comment=%q", got)
	}
	patched := patchVersion(s, "1.2.3")
	if specField(patched, "Version") != "1.2.3" {
		t.Fatalf("patched version %q", specField(patched, "Version"))
	}
}

func TestPatchSourceArchive(t *testing.T) {
	spec := "" +
		"Name: ffmpeg\n" +
		"Version: 8.1.2\n" +
		"Source0:        %{name}-%{version}.tar.gz\n" +
		"Source1:        extra.tar.gz\n" +
		"Patch0:         extra.patch\n" +
		"# Source0: keep.tar.xz\n"
	got := patchSourceArchive(spec)
	if !strings.Contains(got, "Source0:        %{name}-%{version}.tar.bz2\n") {
		t.Fatalf("spec Source0 not rewritten:\n%s", got)
	}
	if !strings.Contains(got, "Source1:        extra.tar.gz\n") {
		t.Fatalf("Source1 changed:\n%s", got)
	}
	if !strings.Contains(got, "Patch0:         extra.patch\n") {
		t.Fatalf("Patch0 changed:\n%s", got)
	}
	if !strings.Contains(got, "# Source0: keep.tar.xz\n") {
		t.Fatalf("comment changed:\n%s", got)
	}

	bare := patchSourceArchive("Source: %{name}-%{version}.tar.xz\n")
	if bare != "Source: %{name}-%{version}.tar.bz2\n" {
		t.Fatalf("Source tag: %q", bare)
	}
	if got := patchSourceArchive("Source10: %{name}-%{version}.tar.gz\n"); strings.Contains(got, ".tar.bz2") {
		t.Fatalf("Source10 rewritten: %q", got)
	}
	same := "Source0: %{name}-%{version}.tar.bz2\n"
	if patchSourceArchive(same) != same {
		t.Fatal("tar.bz2 should stay")
	}

	yaml := "" +
		"Name: demo\n" +
		"Sources:\n" +
		"    - '%{name}-%{version}.tar.gz'\n" +
		"    - 'extra.tar.gz'\n" +
		"Patches:\n" +
		"    - 'extra.patch'\n"
	got = patchSourceArchive(yaml)
	if !strings.Contains(got, "    - '%{name}-%{version}.tar.bz2'\n") {
		t.Fatalf("yaml Source0 not rewritten:\n%s", got)
	}
	if !strings.Contains(got, "    - 'extra.tar.gz'\n") {
		t.Fatalf("later yaml source changed:\n%s", got)
	}
	if !strings.Contains(got, "    - 'extra.patch'\n") {
		t.Fatalf("yaml patch changed:\n%s", got)
	}

	for _, suf := range []string{".tgz", ".tar.xz", ".txz", ".tar.zst", ".tar.lzma", ".tbz2", ".zip", ".tar"} {
		in := "Source0: %{name}-%{version}" + suf + "\n"
		out := patchSourceArchive(in)
		want := "Source0: %{name}-%{version}.tar.bz2\n"
		if out != want {
			t.Fatalf("%s -> %q", suf, out)
		}
	}

	url := patchSourceArchive("Source0: https://example.com/%{name}-%{version}.tar.gz#/%{name}-%{version}.tar.gz\n")
	if url != "Source0: https://example.com/%{name}-%{version}.tar.gz#/%{name}-%{version}.tar.bz2\n" {
		t.Fatalf("url local name: %q", url)
	}
}

func TestResolveTarget(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "rpm", "reversegearhead.yaml")
	if err := os.MkdirAll(filepath.Dir(yamlPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yamlPath, []byte("Name: reversegearhead\n"), 0644); err != nil {
		t.Fatal(err)
	}
	project, pkg, err := resolveTarget(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	if project != dir || pkg != yamlPath {
		t.Fatalf("project %s pkg %s", project, pkg)
	}
	specPath := filepath.Join(dir, "app.spec")
	if err := os.WriteFile(specPath, []byte("Name: app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	project, pkg, err = resolveTarget(specPath)
	if err != nil {
		t.Fatal(err)
	}
	if project != dir || pkg != specPath {
		t.Fatalf("spec project %s pkg %s", project, pkg)
	}
	if _, _, err := resolveTarget(dir); err == nil {
		t.Fatal("expected a directory to fail")
	}
	if _, _, err := resolveTarget(filepath.Join(dir, "missing.yaml")); err == nil {
		t.Fatal("expected a missing file to fail")
	}
}

func TestPrepareStage(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "rpm"), 0755); err != nil {
		t.Fatal(err)
	}
	yaml := `Name: demo
Version: 1.0
Sources:
- '%{name}-%{version}.tar.bz2'
`
	yamlPath := filepath.Join(dir, "rpm", "demo.yaml")
	if err := os.WriteFile(yamlPath, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo.so"), []byte("shared"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "demo.h"), []byte("hdr"), 0644); err != nil {
		t.Fatal(err)
	}

	top, script, cleanup, err := prepareStage(yamlPath, yaml, "demo", "1.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := os.Stat(script); err != nil {
		t.Fatal(err)
	}
	staged, err := os.ReadFile(filepath.Join(top, "rpm", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(top, "SOURCES", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(source) != string(staged) {
		t.Fatalf("SOURCES/demo.yaml = %q", source)
	}
	if _, err := os.Stat(filepath.Join(top, "demo.so")); err == nil {
		t.Fatal("should not copy project tree")
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "demo-1.0.tar.bz2")); err == nil {
		t.Fatal("should not pack Source0 tarball")
	}
}

func TestPrepareStageDeclaredSources(t *testing.T) {
	dir := t.TempDir()
	rpm := filepath.Join(dir, "rpm")
	if err := os.MkdirAll(rpm, 0755); err != nil {
		t.Fatal(err)
	}
	spec := `Name: ffmpeg
Version: 8.1.2
Source:         %{name}-%{version}.tar.bz2
Source1:        enable_decoders
Source2:        enable_encoders
Patch0:         extra.patch
Source3:        https://example.com/upstream.tar.gz
`
	specPath := filepath.Join(rpm, "ffmpeg.spec")
	if err := os.WriteFile(specPath, []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"enable_decoders", "enable_encoders", "extra.patch", "notes.txt"} {
		if err := os.WriteFile(filepath.Join(rpm, name), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("int main(){}"), 0644); err != nil {
		t.Fatal(err)
	}

	top, _, cleanup, err := prepareStage(specPath, spec, "ffmpeg", "8.1.2", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	for _, name := range []string{"enable_decoders", "enable_encoders", "extra.patch"} {
		body, err := os.ReadFile(filepath.Join(top, "SOURCES", name))
		if err != nil {
			t.Fatal(err)
		}
		if string(body) != name {
			t.Fatalf("SOURCES/%s = %q", name, body)
		}
	}
	for _, name := range []string{"notes.txt", "ffmpeg-8.1.2.tar.bz2", "upstream.tar.gz", "ffmpeg.spec", "main.c"} {
		if _, err := os.Stat(filepath.Join(top, "SOURCES", name)); err == nil {
			t.Fatalf("SOURCES should not contain %s", name)
		}
	}
}

func TestIsPackageArchive(t *testing.T) {
	if !isPackageArchive("valhalla-lite-3.4.0.tar.gz", "valhalla-lite", "3.4.0") {
		t.Fatal("tar.gz Source0")
	}
	if !isPackageArchive("valhalla-lite-3.4.0.tar.bz2", "valhalla-lite", "3.4.0") {
		t.Fatal("tar.bz2 Source0")
	}
	if isPackageArchive("extra.tar.gz", "valhalla-lite", "3.4.0") {
		t.Fatal("unrelated archive")
	}
	if isPackageArchive("libvalhalla.pc", "valhalla-lite", "3.4.0") {
		t.Fatal("non-archive source")
	}
}

func TestPrepareStageGzipSource0(t *testing.T) {
	dir := t.TempDir()
	rpm := filepath.Join(dir, "rpm")
	if err := os.MkdirAll(rpm, 0755); err != nil {
		t.Fatal(err)
	}
	spec := "Name: valhalla-lite\nVersion: 3.4.0\nSource: %{name}-%{version}.tar.gz\nSource1: libvalhalla.pc\nPatch0: 0001-drop-cmake-required-version-to-3.8.patch\n"
	specPath := filepath.Join(rpm, "valhalla-lite-devel.spec")
	if err := os.WriteFile(specPath, []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rpm, "libvalhalla.pc"), []byte("pc"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(rpm, "0001-drop-cmake-required-version-to-3.8.patch"), []byte("patch"), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err := prepareStage(specPath, spec, "valhalla-lite", "3.4.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "libvalhalla.pc")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "0001-drop-cmake-required-version-to-3.8.patch")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "valhalla-lite-3.4.0.tar.gz")); err == nil {
		t.Fatal("package tar.gz should not be required next to the spec")
	}
}

func TestPrepareStageRewritesSource0(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "demo-1.0.tar.bz2")
	if err := os.WriteFile(archive, []byte("bz2"), 0644); err != nil {
		t.Fatal(err)
	}

	yamlDir := filepath.Join(dir, "yaml")
	if err := os.MkdirAll(yamlDir, 0755); err != nil {
		t.Fatal(err)
	}
	yaml := "Name: demo\nVersion: 1.0\nSources:\n- '%{name}-%{version}.tar.gz'\n- 'notes.txt'\n- 'demo.yaml'\n"
	yamlPath := filepath.Join(yamlDir, "demo.yaml")
	if err := os.WriteFile(yamlPath, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(yamlDir, "notes.txt"), []byte("notes"), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err := prepareStage(yamlPath, yaml, "demo", "1.0", archive, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, err := os.ReadFile(filepath.Join(top, "rpm", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "- '%{name}-%{version}.tar.bz2'\n") {
		t.Fatalf("yaml:\n%s", body)
	}
	if strings.Contains(string(body), ".tar.gz") {
		t.Fatalf("yaml still names gzip:\n%s", body)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "demo-1.0.tar.bz2")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "notes.txt")); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(top, "SOURCES", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(source) != string(body) {
		t.Fatalf("SOURCES/demo.yaml = %q", source)
	}

	specDir := filepath.Join(dir, "spec")
	if err := os.MkdirAll(specDir, 0755); err != nil {
		t.Fatal(err)
	}
	spec := "Name: ffmpeg\nVersion: 8.1.2\nSource0: %{name}-%{version}.tar.xz\nSource1: enable_decoders\n"
	specPath := filepath.Join(specDir, "ffmpeg.spec")
	if err := os.WriteFile(specPath, []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(specDir, "enable_decoders"), []byte("dec"), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err = prepareStage(specPath, spec, "ffmpeg", "8.1.2", archive, "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, err = os.ReadFile(filepath.Join(top, "SPECS", "ffmpeg.spec"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "Source0: %{name}-%{version}.tar.bz2\n") {
		t.Fatalf("spec:\n%s", body)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "enable_decoders")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "ffmpeg-8.1.2.tar.xz")); err == nil {
		t.Fatal("should not stage the upstream archive name")
	}

	// In-place builds do not pack a tarball. Source0 is the package archive,
	// so the spec's original compression is not required next to the spec.
	top, _, cleanup, err = prepareStage(specPath, spec, "ffmpeg", "8.1.2", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "enable_decoders")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "ffmpeg-8.1.2.tar.xz")); err == nil {
		t.Fatal("in-place should not require the package archive")
	}
	staged, err := os.ReadFile(filepath.Join(top, "SPECS", "ffmpeg.spec"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(staged), "Source0: %{name}-%{version}.tar.xz\n") {
		t.Fatalf("in-place should keep the spec Source0 name:\n%s", staged)
	}
}

func TestPrepareStageOmitsMissingSpectacleSources(t *testing.T) {
	dir := t.TempDir()
	spec := "" +
		"Name: picoplayer\n" +
		"Version: 1.6.0\n" +
		"Source0: %{name}-%{version}.tar.bz2\n" +
		"Source100: picoplayer.yaml\n" +
		"Source101: %{name}-rpmlintrc\n" +
		"Source1: enable_decoders\n"
	specPath := filepath.Join(dir, "picoplayer.spec")
	if err := os.WriteFile(specPath, []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "enable_decoders"), []byte("dec"), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err := prepareStage(specPath, spec, "picoplayer", "1.6.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, err := os.ReadFile(filepath.Join(top, "SPECS", "picoplayer.spec"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "picoplayer.yaml") || strings.Contains(text, "rpmlintrc") {
		t.Fatalf("spec still names spectacle sources:\n%s", text)
	}
	if !strings.Contains(text, "Source0: %{name}-%{version}.tar.bz2\n") || !strings.Contains(text, "Source1: enable_decoders\n") {
		t.Fatalf("spec:\n%s", text)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "enable_decoders")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "picoplayer.yaml")); err == nil {
		t.Fatal("omitted yaml was staged")
	}

	if err := os.WriteFile(filepath.Join(dir, "picoplayer.yaml"), []byte("Name: picoplayer\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "picoplayer-rpmlintrc"), []byte("addFilter\n"), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err = prepareStage(specPath, spec, "picoplayer", "1.6.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, err = os.ReadFile(filepath.Join(top, "SPECS", "picoplayer.spec"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "Source100: picoplayer.yaml\n") || !strings.Contains(string(body), "Source101: %{name}-rpmlintrc\n") {
		t.Fatalf("spec:\n%s", body)
	}
	for _, name := range []string{"picoplayer.yaml", "picoplayer-rpmlintrc", "enable_decoders"} {
		if _, err := os.Stat(filepath.Join(top, "SOURCES", name)); err != nil {
			t.Fatal(err)
		}
	}

	yamlDir := filepath.Join(dir, "yaml")
	if err := os.MkdirAll(yamlDir, 0755); err != nil {
		t.Fatal(err)
	}
	yaml := "Name: demo\nVersion: 1.0\nSources:\n- '%{name}-%{version}.tar.bz2'\n- '%{name}-rpmlintrc'\n- 'notes.txt'\n"
	yamlPath := filepath.Join(yamlDir, "demo.yaml")
	if err := os.WriteFile(yamlPath, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(yamlDir, "notes.txt"), []byte("notes"), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err = prepareStage(yamlPath, yaml, "demo", "1.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	staged, err := os.ReadFile(filepath.Join(top, "rpm", "demo.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(staged), "rpmlintrc") {
		t.Fatalf("yaml still names rpmlintrc:\n%s", staged)
	}
	if !strings.Contains(string(staged), "- 'notes.txt'\n") {
		t.Fatalf("yaml:\n%s", staged)
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "notes.txt")); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareStageMissingDeclaredSource(t *testing.T) {
	dir := t.TempDir()
	spec := "Name: ffmpeg\nVersion: 8.1.2\nSource1: enable_decoders\n"
	specPath := filepath.Join(dir, "ffmpeg.spec")
	if err := os.WriteFile(specPath, []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	_, _, cleanup, err := prepareStage(specPath, spec, "ffmpeg", "8.1.2", "", "")
	if cleanup != nil {
		defer cleanup()
	}
	if err == nil || !strings.Contains(err.Error(), "enable_decoders") {
		t.Fatalf("error %v", err)
	}
}

func TestPrepareStageSource(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("int main(){}"), 0644); err != nil {
		t.Fatal(err)
	}
	yaml := "Name: srcpkg\nVersion: 2\nSources:\n- '%{name}-%{version}.tar.bz2'\n"
	yamlPath := filepath.Join(dir, "srcpkg.yaml")
	if err := os.WriteFile(yamlPath, []byte(yaml), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err := prepareStage(yamlPath, yaml, "srcpkg", "2", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	staged, err := os.ReadFile(filepath.Join(top, "rpm", "srcpkg.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(top, "SOURCES", "srcpkg.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(source) != string(staged) {
		t.Fatalf("SOURCES/srcpkg.yaml = %q", source)
	}
	if _, err := os.Stat(filepath.Join(top, "main.c")); err == nil {
		t.Fatal("should not copy project tree")
	}
	if _, err := os.Stat(filepath.Join(top, "SOURCES", "srcpkg-2.tar.bz2")); err == nil {
		t.Fatal("should not pack Source0 tarball")
	}
}

func TestGitArchive(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", args, out)
		}
	}
	run("init")
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("int main(){return 0;}"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("Makefile\nharbour-speedtest\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.c", ".gitignore")
	run("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(dir, "Makefile"), []byte("all:\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "harbour-speedtest"), []byte("bin"), 0644); err != nil {
		t.Fatal(err)
	}

	tarPath, cleanup, err := writeGitArchive(dir, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	f, err := os.Open(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(bzip2.NewReader(f))
	names := map[string]bool{}
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names[h.Name] = true
	}
	if !names["demo-1.0/main.c"] {
		t.Fatalf("missing source: %v", names)
	}
	if !names["demo-1.0/.git/HEAD"] {
		t.Fatalf("missing .git: %v", names)
	}
	if names["demo-1.0/Makefile"] || names["demo-1.0/harbour-speedtest"] {
		t.Fatalf("archive includes build output: %v", names)
	}
}

func TestGitArchiveHistory(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = testGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", args, out)
		}
	}
	out := func(args ...string) string {
		t.Helper()
		return gitOut(t, dir, args...)
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("int main(){return 0;}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.c")
	run("commit", "-qm", "init")
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("int main(){return 1;}\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.c")
	run("commit", "-qm", "second")
	run("tag", "-a", "v1", "-m", "v1")
	run("checkout", "-q", "-b", "other")
	if err := os.WriteFile(filepath.Join(dir, "other.c"), []byte("nope\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "other.c")
	run("commit", "-qm", "side")
	run("tag", "side")
	run("checkout", "-q", "main")
	if err := os.WriteFile(filepath.Join(dir, "dirty.txt"), []byte("dirty\n"), 0644); err != nil {
		t.Fatal(err)
	}

	head := out("rev-parse", "HEAD")
	side := out("rev-parse", "side^{commit}")
	status := out("status", "--porcelain")

	tarPath, cleanup, err := writeGitArchive(dir, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if got := out("rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD changed: %s -> %s", head, got)
	}
	if got := out("status", "--porcelain"); got != status {
		t.Fatalf("status changed:\n%s\n->\n%s", status, got)
	}

	root := extractArchiveRoot(t, tarPath)
	if got := gitOut(t, root, "rev-parse", "HEAD"); got != head {
		t.Fatalf("archived HEAD %s, want %s", got, head)
	}
	if got := gitOut(t, root, "status", "--porcelain"); got != "" {
		t.Fatalf("archived status:\n%s", got)
	}
	if got := gitOut(t, root, "describe", "--tags"); got != "v1" {
		t.Fatalf("describe %s", got)
	}
	if got := gitOut(t, root, "rev-list", "--count", "HEAD"); got != "2" {
		t.Fatalf("rev-list count %s", got)
	}
	if gitAtOk(t, root, "cat-file", "-e", side) {
		t.Fatal("archive contains the other branch")
	}
	refs := gitOut(t, root, "show-ref")
	if strings.Contains(refs, "refs/remotes/") || strings.Contains(refs, "refs/heads/other") || strings.Contains(refs, "refs/tags/side") {
		t.Fatalf("refs:\n%s", refs)
	}
	if !strings.Contains(refs, "refs/heads/main") || !strings.Contains(refs, "refs/tags/v1") {
		t.Fatalf("refs:\n%s", refs)
	}
	cfg, err := os.ReadFile(filepath.Join(root, ".git", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(cfg, []byte("[remote")) || bytes.Contains(cfg, []byte(dir)) {
		t.Fatalf("config:\n%s", cfg)
	}
	if _, err := os.Stat(filepath.Join(root, ".git", "logs")); !os.IsNotExist(err) {
		t.Fatalf("reflog present: %v", err)
	}
	gitOut(t, root, "fsck", "--full")
}

func TestOmitCaseConflicts(t *testing.T) {
	got := omitCaseConflicts([]string{"refs/heads/main"}, []string{
		"refs/tags/V9",
		"refs/tags/v1",
		"refs/tags/v9",
		"refs/tags/v1/extra",
	})
	want := []string{"refs/tags/V9", "refs/tags/v1"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestGitArchiveCaseCollidingTags(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = testGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", args, out)
		}
	}
	run("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.c")
	run("commit", "-qm", "first")
	if err := os.WriteFile(filepath.Join(dir, "main.c"), []byte("b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "main.c")
	run("commit", "-qm", "second")
	run("tag", "v9")
	head := gitOut(t, dir, "rev-parse", "HEAD")
	run("checkout", "-q", "-b", "other")
	if err := os.WriteFile(filepath.Join(dir, "other.c"), []byte("nope\n"), 0644); err != nil {
		t.Fatal(err)
	}
	run("add", "other.c")
	run("commit", "-qm", "side")
	side := gitOut(t, dir, "rev-parse", "HEAD")
	run("checkout", "-q", "main")
	run("pack-refs", "--all")
	addPackedRef(t, filepath.Join(dir, ".git", "packed-refs"), head, "refs/tags/V9")

	tarPath, cleanup, err := writeGitArchive(dir, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	root := extractArchiveRoot(t, tarPath)
	if got := gitOut(t, root, "rev-parse", "HEAD"); got != head {
		t.Fatalf("archived HEAD %s, want %s", got, head)
	}
	if got := gitOut(t, root, "status", "--porcelain"); got != "" {
		t.Fatalf("archived status:\n%s", got)
	}
	if gitAtOk(t, root, "cat-file", "-e", side) {
		t.Fatal("archive contains the other branch")
	}
	refs := gitOut(t, root, "show-ref")
	if hasPackedRef(refs, "refs/tags/V9") == hasPackedRef(refs, "refs/tags/v9") {
		t.Fatalf("expected one tag casing:\n%s", refs)
	}
	gitOut(t, root, "fsck", "--full")
}

func hasPackedRef(refs, name string) bool {
	for _, line := range strings.Split(refs, "\n") {
		if strings.HasSuffix(line, " "+name) {
			return true
		}
	}
	return false
}

func addPackedRef(t *testing.T, path, sha, ref string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "^") {
			continue
		}
		lines = append(lines, line)
	}
	lines = append(lines, sha+" "+ref)
	sort.Slice(lines, func(i, j int) bool {
		return strings.SplitN(lines[i], " ", 2)[1] < strings.SplitN(lines[j], " ", 2)[1]
	})
	var b strings.Builder
	b.WriteString("# pack-refs with: peeled fully-peeled sorted\n")
	for _, line := range lines {
		b.WriteString(line)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestGitArchiveShallowHistory(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")

	root := t.TempDir()
	src := filepath.Join(root, "src")
	shallow := filepath.Join(root, "shallow")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	gitAt(t, src, "", "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(src, "main.c"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, src, "", "add", "main.c")
	gitAt(t, src, "", "commit", "-qm", "first")
	first := gitOut(t, src, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(src, "main.c"), []byte("b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, src, "", "add", "main.c")
	gitAt(t, src, "", "commit", "-qm", "second")
	gitAt(t, root, "", "clone", "-q", "--depth", "1", "file://"+src, shallow)

	tarPath, cleanup, err := writeGitArchive(shallow, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	extracted := extractArchiveRoot(t, tarPath)
	if got := gitOut(t, extracted, "status", "--porcelain"); got != "" {
		t.Fatalf("archived status:\n%s", got)
	}
	if got := gitOut(t, extracted, "rev-list", "--count", "HEAD"); got != "1" {
		t.Fatalf("rev-list count %s", got)
	}
	if gitAtOk(t, extracted, "cat-file", "-e", first) {
		t.Fatal("shallow archive contains the parent commit")
	}
	if _, err := os.Stat(filepath.Join(extracted, ".git", "shallow")); err != nil {
		t.Fatal(err)
	}
}

func TestGitArchiveSubmodules(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")

	root := t.TempDir()
	leaf := filepath.Join(root, "leaf")
	mid := filepath.Join(root, "mid")
	parent := filepath.Join(root, "parent")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v: %s", dir, args, out)
		}
	}
	out := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		b, err := cmd.Output()
		if err != nil {
			t.Fatalf("git -C %s %v: %v", dir, args, err)
		}
		return strings.TrimSpace(string(b))
	}
	initRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
	}

	initRepo(leaf)
	if err := os.WriteFile(filepath.Join(leaf, "leaf.txt"), []byte("leaf\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(leaf, "add", "leaf.txt")
	git(leaf, "commit", "-qm", "leaf")

	initRepo(mid)
	if err := os.WriteFile(filepath.Join(mid, "mid.txt"), []byte("mid\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(mid, "add", "mid.txt")
	git(mid, "commit", "-qm", "mid")
	git(mid, "submodule", "add", "--", leaf, "nested")
	git(mid, "commit", "-qm", "add-nested")

	initRepo(parent)
	if err := os.WriteFile(filepath.Join(parent, "top.txt"), []byte("top\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(parent, "add", "top.txt")
	git(parent, "commit", "-qm", "top")
	git(parent, "submodule", "add", "--", mid, "vendor")
	git(parent, "submodule", "update", "--init", "--recursive")
	git(parent, "commit", "-qm", "add-vendor")

	// URLs in HEAD must not be reachable. Objects stay in .git/modules.
	vendor := filepath.Join(parent, "vendor")
	rewriteGitmodulesURL(t, filepath.Join(vendor, ".gitmodules"), leaf, "https://127.0.0.1:1/leaf.git")
	git(vendor, "add", ".gitmodules")
	git(vendor, "commit", "-qm", "dead-nested-url")
	git(parent, "add", "vendor")
	rewriteGitmodulesURL(t, filepath.Join(parent, ".gitmodules"), mid, "https://127.0.0.1:1/mid.git")
	git(parent, "add", ".gitmodules")
	git(parent, "commit", "-qm", "dead-urls")

	if err := os.WriteFile(filepath.Join(parent, "dirty.txt"), []byte("dirty\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "vendor", "mid.txt"), []byte("dirty-mid\n"), 0644); err != nil {
		t.Fatal(err)
	}

	head := out(parent, "rev-parse", "HEAD")
	status := out(parent, "status", "--porcelain")

	tarPath, cleanup, err := writeGitArchive(parent, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	if got := out(parent, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD changed: %s -> %s", head, got)
	}
	if got := out(parent, "status", "--porcelain"); got != status {
		t.Fatalf("status changed:\n%s\n->\n%s", status, got)
	}

	files := tarFiles(t, tarPath)
	if files["demo-1.0/top.txt"] != "top\n" {
		t.Fatalf("top.txt: %q", files["demo-1.0/top.txt"])
	}
	if files["demo-1.0/vendor/mid.txt"] != "mid\n" {
		t.Fatalf("mid.txt: %q", files["demo-1.0/vendor/mid.txt"])
	}
	if files["demo-1.0/vendor/nested/leaf.txt"] != "leaf\n" {
		t.Fatalf("leaf.txt: %q", files["demo-1.0/vendor/nested/leaf.txt"])
	}
	if _, ok := files["demo-1.0/dirty.txt"]; ok {
		t.Fatal("archive includes untracked dirty.txt")
	}

	extracted := extractArchiveRoot(t, tarPath)
	if got := gitOut(t, extracted, "status", "--porcelain"); got != "" {
		t.Fatalf("archived status:\n%s", got)
	}
	wantVendor := out(parent, "rev-parse", "HEAD:vendor")
	if got := gitOut(t, filepath.Join(extracted, "vendor"), "rev-parse", "HEAD"); got != wantVendor {
		t.Fatalf("vendor HEAD %s, want %s", got, wantVendor)
	}
	wantNested := out(vendor, "rev-parse", "HEAD:nested")
	if got := gitOut(t, filepath.Join(extracted, "vendor", "nested"), "rev-parse", "HEAD"); got != wantNested {
		t.Fatalf("nested HEAD %s, want %s", got, wantNested)
	}
	gitdir, err := os.ReadFile(filepath.Join(extracted, "vendor", "nested", ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gitdir) != "gitdir: ../../.git/modules/vendor/modules/nested\n" {
		t.Fatalf("nested .git = %q", gitdir)
	}
	cfg, err := os.ReadFile(filepath.Join(extracted, ".git", "modules", "vendor", "modules", "nested", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(cfg, []byte("\tworktree = ../../../../../vendor/nested\n")) {
		t.Fatalf("nested config:\n%s", cfg)
	}
}

func TestGitArchiveFetchesMissingSubmodule(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")

	root := t.TempDir()
	leaf := filepath.Join(root, "leaf")
	parent := filepath.Join(root, "parent")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v: %s", dir, args, out)
		}
	}
	initRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
	}

	initRepo(leaf)
	if err := os.WriteFile(filepath.Join(leaf, "leaf.txt"), []byte("leaf\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(leaf, "add", "leaf.txt")
	git(leaf, "commit", "-qm", "leaf")

	initRepo(parent)
	if err := os.WriteFile(filepath.Join(parent, "top.txt"), []byte("top\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(parent, "add", "top.txt")
	git(parent, "commit", "-qm", "top")
	git(parent, "submodule", "add", "--", leaf, "vendor")
	git(parent, "commit", "-qm", "add-vendor")

	// Not checked out, as on a clean clone: no module git dir and no work tree.
	if err := os.RemoveAll(filepath.Join(parent, ".git", "modules", "vendor")); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(parent, "vendor")); err != nil {
		t.Fatal(err)
	}

	tarPath, cleanup, err := writeGitArchive(parent, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	files := tarFiles(t, tarPath)
	if files["demo-1.0/top.txt"] != "top\n" {
		t.Fatalf("top.txt: %q", files["demo-1.0/top.txt"])
	}
	if files["demo-1.0/vendor/leaf.txt"] != "leaf\n" {
		t.Fatalf("leaf.txt: %q", files["demo-1.0/vendor/leaf.txt"])
	}
	extracted := extractArchiveRoot(t, tarPath)
	if got := gitOut(t, extracted, "status", "--porcelain"); got != "" {
		t.Fatalf("archived status:\n%s", got)
	}
	want := gitOut(t, leaf, "rev-parse", "HEAD")
	if got := gitOut(t, filepath.Join(extracted, "vendor"), "rev-parse", "HEAD"); got != want {
		t.Fatalf("vendor HEAD %s, want %s", got, want)
	}
}

func TestGitArchiveUpdateNone(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")

	root := t.TempDir()
	leaf := filepath.Join(root, "leaf")
	mid := filepath.Join(root, "mid")
	parent := filepath.Join(root, "parent")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v: %s", dir, args, out)
		}
	}
	initRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
	}

	initRepo(leaf)
	if err := os.WriteFile(filepath.Join(leaf, "leaf.txt"), []byte("leaf\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(leaf, "add", "leaf.txt")
	git(leaf, "commit", "-qm", "leaf")

	initRepo(mid)
	if err := os.WriteFile(filepath.Join(mid, "mid.txt"), []byte("mid\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(mid, "add", "mid.txt")
	git(mid, "commit", "-qm", "mid")
	git(mid, "submodule", "add", "--", leaf, "nested")
	data, err := os.ReadFile(filepath.Join(mid, ".gitmodules"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mid, ".gitmodules"), append(data, []byte("\tupdate = none\n")...), 0644); err != nil {
		t.Fatal(err)
	}
	git(mid, "add", ".gitmodules")
	git(mid, "commit", "-qm", "update-none")

	initRepo(parent)
	if err := os.WriteFile(filepath.Join(parent, "top.txt"), []byte("top\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(parent, "add", "top.txt")
	git(parent, "commit", "-qm", "top")
	git(parent, "submodule", "add", "--", mid, "vendor")
	git(parent, "commit", "-qm", "add-vendor")

	// A recursive update stops at update=none. The archive fetch must not.
	nestedModules := filepath.Join(parent, ".git", "modules", "vendor", "modules")
	if err := os.RemoveAll(nestedModules); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(parent, "vendor", "nested")); err != nil {
		t.Fatal(err)
	}

	tarPath, cleanup, err := writeGitArchive(parent, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	files := tarFiles(t, tarPath)
	if files["demo-1.0/vendor/mid.txt"] != "mid\n" {
		t.Fatalf("mid.txt: %q", files["demo-1.0/vendor/mid.txt"])
	}
	if files["demo-1.0/vendor/nested/leaf.txt"] != "leaf\n" {
		t.Fatalf("leaf.txt: %q", files["demo-1.0/vendor/nested/leaf.txt"])
	}
}

func TestGitArchiveSkipsUnreachableSubmodule(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")

	root := t.TempDir()
	leaf := filepath.Join(root, "leaf")
	parent := filepath.Join(root, "parent")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v: %s", dir, args, out)
		}
	}
	initRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
	}

	initRepo(leaf)
	if err := os.WriteFile(filepath.Join(leaf, "leaf.txt"), []byte("leaf\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(leaf, "add", "leaf.txt")
	git(leaf, "commit", "-qm", "leaf")

	initRepo(parent)
	if err := os.WriteFile(filepath.Join(parent, "top.txt"), []byte("top\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(parent, "add", "top.txt")
	git(parent, "commit", "-qm", "top")
	git(parent, "submodule", "add", "--", leaf, "vendor")
	rewriteGitmodulesURL(t, filepath.Join(parent, ".gitmodules"), leaf, "https://127.0.0.1:1/leaf.git")
	git(parent, "add", ".gitmodules")
	git(parent, "commit", "-qm", "dead-url")
	git(parent, "submodule", "deinit", "-f", "vendor")
	if err := os.RemoveAll(filepath.Join(parent, ".git", "modules", "vendor")); err != nil {
		t.Fatal(err)
	}

	tarPath, cleanup, err := writeGitArchive(parent, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	files := tarFiles(t, tarPath)
	if files["demo-1.0/top.txt"] != "top\n" {
		t.Fatalf("top.txt: %q", files["demo-1.0/top.txt"])
	}
	if _, ok := files["demo-1.0/vendor/leaf.txt"]; ok {
		t.Fatal("archive includes a submodule whose commit could not be fetched")
	}
}

func TestGitArchiveSubmoduleHistory(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")

	root := t.TempDir()
	leaf := filepath.Join(root, "leaf")
	parent := filepath.Join(root, "parent")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = testGitEnv()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git -C %s %v: %s", dir, args, out)
		}
	}
	initRepo := func(dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q", "-b", "main")
	}

	initRepo(leaf)
	if err := os.WriteFile(filepath.Join(leaf, "leaf.txt"), []byte("leaf\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(leaf, "add", "leaf.txt")
	git(leaf, "commit", "-qm", "leaf")
	pinned := gitOut(t, leaf, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(leaf, "later.txt"), []byte("later\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(leaf, "add", "later.txt")
	git(leaf, "commit", "-qm", "later")
	later := gitOut(t, leaf, "rev-parse", "HEAD")

	initRepo(parent)
	if err := os.WriteFile(filepath.Join(parent, "top.txt"), []byte("top\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(parent, "add", "top.txt")
	git(parent, "commit", "-qm", "top")
	git(parent, "submodule", "add", "--", leaf, "vendor")
	git(filepath.Join(parent, "vendor"), "checkout", "-q", pinned)
	git(parent, "add", "vendor")
	git(parent, "commit", "-qm", "pin")
	git(parent, "checkout", "-q", "-b", "other")
	if err := os.WriteFile(filepath.Join(parent, "other.txt"), []byte("other\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(parent, "add", "other.txt")
	git(parent, "commit", "-qm", "other")
	other := gitOut(t, parent, "rev-parse", "HEAD")
	git(parent, "checkout", "-q", "main")
	// The submodule clone still has the later commit. The archive must not.
	git(filepath.Join(parent, "vendor"), "cat-file", "-e", later)

	tarPath, cleanup, err := writeGitArchive(parent, "demo", "1.0")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()

	extracted := extractArchiveRoot(t, tarPath)
	if got := gitOut(t, extracted, "status", "--porcelain"); got != "" {
		t.Fatalf("archived status:\n%s", got)
	}
	if got := gitOut(t, filepath.Join(extracted, "vendor"), "rev-parse", "HEAD"); got != pinned {
		t.Fatalf("vendor HEAD %s, want %s", got, pinned)
	}
	if got := gitOut(t, filepath.Join(extracted, "vendor"), "status", "--porcelain"); got != "" {
		t.Fatalf("vendor status:\n%s", got)
	}
	if gitAtOk(t, filepath.Join(extracted, "vendor"), "cat-file", "-e", later) {
		t.Fatal("submodule git contains a commit after the recorded one")
	}
	if gitAtOk(t, extracted, "cat-file", "-e", other) {
		t.Fatal("archive contains the other branch")
	}
	gitdir, err := os.ReadFile(filepath.Join(extracted, "vendor", ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gitdir) != "gitdir: ../.git/modules/vendor\n" {
		t.Fatalf("vendor .git = %q", gitdir)
	}
	cfg, err := os.ReadFile(filepath.Join(extracted, ".git", "modules", "vendor", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(cfg, []byte("worktree = ../../../vendor\n")) {
		t.Fatalf("vendor config:\n%s", cfg)
	}
	if _, err := os.Stat(filepath.Join(extracted, ".git", "modules", "vendor", "HEAD")); err != nil {
		t.Fatal(err)
	}
	head, err := os.ReadFile(filepath.Join(extracted, ".git", "modules", "vendor", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(string(head), "ref:") {
		t.Fatalf("submodule HEAD is not detached: %s", head)
	}
	gitOut(t, extracted, "fsck", "--full")
	gitOut(t, filepath.Join(extracted, "vendor"), "fsck", "--full")
}

func testGitEnv() []string {
	env := make([]string, 0, len(os.Environ()))
	for _, e := range os.Environ() {
		k, _, ok := strings.Cut(e, "=")
		if !ok || strings.HasPrefix(k, "GIT_") {
			continue
		}
		env = append(env, e)
	}
	return append(env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test",
		"GIT_COMMITTER_EMAIL=test@example.com",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=init.defaultBranch",
		"GIT_CONFIG_VALUE_0=main",
		"GIT_CONFIG_KEY_1=protocol.file.allow",
		"GIT_CONFIG_VALUE_1=always",
	)
}

func gitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = testGitEnv()
	b, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git -C %s %v: %s", dir, args, b)
	}
	return strings.TrimSpace(string(b))
}

func gitAtOk(t *testing.T, dir string, args ...string) bool {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = testGitEnv()
	return cmd.Run() == nil
}

func extractArchiveRoot(t *testing.T, tarPath string) string {
	t.Helper()
	dest := t.TempDir()
	f, err := os.Open(tarPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(bzip2.NewReader(f))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(dest, filepath.FromSlash(hdr.Name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0755); err != nil {
				t.Fatal(err)
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				t.Fatal(err)
			}
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			mode := os.FileMode(hdr.Mode) & 0777
			if mode == 0 {
				mode = 0644
			}
			if err := os.WriteFile(target, b, mode); err != nil {
				t.Fatal(err)
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				t.Fatal(err)
			}
		case tar.TypeXHeader, tar.TypeXGlobalHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		default:
			t.Fatalf("tar type %q for %s", hdr.Typeflag, hdr.Name)
		}
	}
	return filepath.Join(dest, "demo-1.0")
}

func rewriteGitmodulesURL(t *testing.T, path, from, to string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(data, []byte(from)) {
		t.Fatalf("%s does not contain %s\n%s", path, from, data)
	}
	if err := os.WriteFile(path, bytes.ReplaceAll(data, []byte(from), []byte(to)), 0644); err != nil {
		t.Fatal(err)
	}
}

func tarFiles(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	tr := tar.NewReader(bzip2.NewReader(f))
	files := map[string]string{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA {
			continue
		}
		b, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[hdr.Name] = string(b)
	}
	return files
}

func TestDockerArgs(t *testing.T) {
	args := dockerBuildArgs("sfosbuild:5.1.0.11-i486", "/ctx", "5.1.0.11", "i486", "linux/386", "deadbeef")
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--platform linux/386",
		"--build-arg SFOS_VERSION=5.1.0.11",
		"--build-arg SFOS_ARCH=i486",
		"--build-arg SFOSBUILD_IMAGE_HASH=deadbeef",
		"-t sfosbuild:5.1.0.11-i486",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}

	run := dockerRunArgs("sfosbuild:5.1.0.11-i486", "linux/386", "i486", "/proj", "/top", "/script.sh", "/cache/m_root", "/home/user", "", true, true, false)
	joined = strings.Join(run, " ")
	for _, want := range []string{
		"run --rm",
		"--network none",
		"--label sfosbuild=1",
		"--platform linux/386",
		"-e SFOS_ARCH=i486",
		"-v /home/user/.cache/simplybs:/home/user/.cache/simplybs",
		"-e SFOS_INPLACE=1",
		"-e SFOS_SOURCE=1",
		"/proj:/build",
		"/top:/rpmbuild",
		"-w /build",
		"/script.sh:/usr/bin/sfos-rpmbuild.sh:ro",
		"/cache/m_root:/root",
		"sfosbuild:5.1.0.11-i486 sh /usr/bin/sfos-rpmbuild.sh",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	if strings.Contains(joined, ":/out") {
		t.Fatalf("output directory must not be bind-mounted: %s", joined)
	}
	if strings.Contains(joined, "-v /home/user:/home/user") {
		t.Fatalf("home must not be mounted: %s", joined)
	}
	if strings.Contains(joined, "/opt/_") {
		t.Fatalf("/opt/_ must not be mounted: %s", joined)
	}
	if strings.Contains(joined, "/home/user/.cache/simplybs:/home/user/.cache/simplybs:ro") {
		t.Fatalf("extra mounts should be writable: %s", joined)
	}
	if strings.Contains(joined, "sfos-asuser") {
		t.Fatalf("build should stay root without --user: %s", joined)
	}

	clean := strings.Join(dockerRunArgs("sfosbuild:5.1.0.11-i486", "linux/386", "i486", "/proj", "/top", "/script.sh", "/cache/m_root", "/home/user", "", false, false, false), " ")
	if strings.Contains(clean, "/proj:/build") || strings.Contains(clean, "SFOS_INPLACE") || strings.Contains(clean, "SFOS_SOURCE") {
		t.Fatalf("clean build should not mount the project: %s", clean)
	}
	if !strings.Contains(clean, "-w /rpmbuild") {
		t.Fatalf("missing rpmbuild workdir in %s", clean)
	}
	if !strings.Contains(clean, "--network none") {
		t.Fatalf("clean build should isolate the network: %s", clean)
	}

	online := strings.Join(dockerRunArgs("sfosbuild:5.1.0.11-i486", "linux/386", "i486", "/proj", "/top", "/script.sh", "/cache/m_root", "/home/user", "", false, false, true), " ")
	if strings.Contains(online, "--network") {
		t.Fatalf("--network should use the default docker network: %s", online)
	}

	asUser := dockerRunArgs("sfosbuild:5.1.0.11-i486", "linux/386", "i486", "/proj", "/top", "/script.sh", "/cache/m_root", "/home/user", "/tmp/asuser.sh", false, false, false)
	joined = strings.Join(asUser, " ")
	if !strings.HasSuffix(joined, "sh /usr/bin/sfos-asuser.sh sh /usr/bin/sfos-rpmbuild.sh") {
		t.Fatalf("user build command: %s", joined)
	}
	if strings.Index(joined, "/tmp/asuser.sh:/usr/bin/sfos-asuser.sh:ro") > strings.Index(joined, "sfosbuild:5.1.0.11-i486") {
		t.Fatalf("asuser setup should precede the image: %s", joined)
	}
}

func TestPublishRPMs(t *testing.T) {
	top := t.TempDir()
	archDir := filepath.Join(top, "RPMS", "aarch64")
	if err := os.MkdirAll(archDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(top, "SRPMS"), 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		filepath.Join(archDir, "sfos_airpods-0.1.0-2.aarch64.rpm"),
		filepath.Join(top, "SRPMS", "sfos_airpods-0.1.0-2.src.rpm"),
		filepath.Join(top, "RPMS", "notes.txt"),
	} {
		if err := os.WriteFile(name, []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(t.TempDir(), "rpms")
	if err := publishRPMs(top, out, false); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(out, "sfos_airpods-0.1.0-2.aarch64.rpm")
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != filepath.Join(archDir, "sfos_airpods-0.1.0-2.aarch64.rpm") {
		t.Fatalf("binary rpm contents %q", got)
	}
	if _, err := os.Stat(filepath.Join(out, "sfos_airpods-0.1.0-2.src.rpm")); !os.IsNotExist(err) {
		t.Fatalf("source rpm copied without --source: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "notes.txt")); !os.IsNotExist(err) {
		t.Fatalf("non-rpm copied: %v", err)
	}

	if err := publishRPMs(top, out, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "sfos_airpods-0.1.0-2.src.rpm")); err != nil {
		t.Fatal(err)
	}

	empty := t.TempDir()
	if err := os.MkdirAll(filepath.Join(empty, "RPMS"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := publishRPMs(empty, out, false); err == nil {
		t.Fatal("expected error when build produced no rpms")
	}
}

func TestImageTag(t *testing.T) {
	root := "/home/user/work/ReverseGearHead"
	if got := imageRepo("sfosbuild", root); got != "sfosbuild_reversegearhead" {
		t.Fatal(got)
	}
	if got := imageTag("sfosbuild", root, "5.1.0.11", "aarch64"); got != "sfosbuild_reversegearhead:5.1.0.11-aarch64" {
		t.Fatal(got)
	}
	if got := imageBuildTag("sfosbuild", root, "5.1.0.11", "aarch64", "abc123"); got != "sfosbuild_reversegearhead:5.1.0.11-aarch64-abc123" {
		t.Fatal(got)
	}
	if got := sanitizeImageName("My Project!!"); got != "my-project" {
		t.Fatal(got)
	}
	if got := sanitizeImageName("..."); got != "workspace" {
		t.Fatal(got)
	}
	// A trailing dash on a path segment (github.com/ozzi-/repo) becomes "-_"
	// once the path is flattened. Docker rejects that mix of separators.
	const flat = "github.com_ozzi-_sensible-volume-control"
	if got := sanitizeImageName(flat); got != "github.com_ozzi-sensible-volume-control" {
		t.Fatal(got)
	}
	if got := imageTag("sfosbuild", "/src/"+flat, "5.2.0.22", "aarch64"); got != "sfosbuild_github.com_ozzi-sensible-volume-control:5.2.0.22-aarch64" {
		t.Fatal(got)
	}
	for _, keep := range []string{"my_project", "my.project", "foo__bar", "foo---bar"} {
		if got := sanitizeImageName(keep); got != keep {
			t.Fatalf("%s sanitized to %s", keep, got)
		}
	}
	for _, tc := range []struct{ in, want string }{
		{"foo___bar", "foo-bar"},
		{"a.-b", "a-b"},
		{"a_.b", "a-b"},
		{"a-_b", "a-b"},
		{"a_-b", "a-b"},
		{"a..b", "a-b"},
	} {
		if got := sanitizeImageName(tc.in); got != tc.want {
			t.Fatalf("%s sanitized to %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestBuildDepsHash(t *testing.T) {
	meta := "Name: demo\nVersion: 1.0\nBuildRequires: gcc\n"
	h1 := buildDepsHash(meta, "1.0", "sha256:base")
	h2 := buildDepsHash(meta, "2.0", "sha256:base")
	if h1 == h2 || h1 == "" {
		t.Fatalf("hash should differ with version: %q %q", h1, h2)
	}
	h3 := buildDepsHash(meta, "2.0", "sha256:base")
	if h2 != h3 {
		t.Fatalf("hash unstable: %q %q", h2, h3)
	}
	if buildDepsHash(meta, "2.0", "sha256:other") == h2 {
		t.Fatal("hash should differ with base image")
	}
}

func TestFindRoot(t *testing.T) {
	root := t.TempDir()
	nested := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(nested, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := findRoot(nested); err == nil {
		t.Fatal("expected missing .sfosbuild")
	}
	if err := os.MkdirAll(filepath.Join(root, ".sfosbuild"), 0755); err != nil {
		t.Fatal(err)
	}
	got, err := findRoot(nested)
	if err != nil {
		t.Fatal(err)
	}
	if got != root {
		t.Fatalf("got %s want %s", got, root)
	}
}

func TestImageHooksDockerfile(t *testing.T) {
	got := imageHooksDockerfile(nil)
	if got != "" {
		t.Fatalf("empty scripts: %q", got)
	}
	got = imageHooksDockerfile([]string{"/proj/.sfosbuild/image/0001-a.sh", "/proj/.sfosbuild/image/0002-b.sh"})
	if !strings.Contains(got, "COPY image-scripts/0001-a.sh /tmp/sfosbuild-image/0001-a.sh") {
		t.Fatalf("missing first copy: %q", got)
	}
	if !strings.Contains(got, "RUN echo \"sfosbuild: image hook 0002-b.sh\" && sh /tmp/sfosbuild-image/0002-b.sh") {
		t.Fatalf("missing second run: %q", got)
	}
	first := strings.Index(got, "0001-a.sh")
	second := strings.Index(got, "0002-b.sh")
	if first < 0 || second < 0 || first > second {
		t.Fatalf("hooks out of order: %q", got)
	}
}

func TestImageScriptsHash(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".sfosbuild", "image")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	empty := imageScriptsHash(root)
	if err := os.WriteFile(filepath.Join(dir, "b.sh"), []byte("echo b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.sh"), []byte("echo a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	h1 := imageScriptsHash(root)
	if h1 == empty || h1 == "" {
		t.Fatal(h1)
	}
	paths := imageScriptPaths(root)
	if len(paths) != 2 || !strings.HasSuffix(paths[0], "a.sh") {
		t.Fatalf("sorted paths %v", paths)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.sh"), []byte("echo a2\n"), 0644); err != nil {
		t.Fatal(err)
	}
	h2 := imageScriptsHash(root)
	if h1 == h2 {
		t.Fatal("hash should change when a script changes")
	}
}

func TestParseShellArgs(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "rpm", "app.yaml")
	if err := os.MkdirAll(filepath.Dir(yamlPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yamlPath, []byte("Name: app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, cmd, err := parseShellArgs([]string{"--rebuild", "5.1.0.11", "armv7a", yamlPath, "sh", "-c", "pwd"})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Rebuild || cfg.Version != "5.1.0.11" || cfg.Arches[0] != "armv7hl" {
		t.Fatalf("%+v", cfg)
	}
	if cfg.Pkg != yamlPath || cfg.Project != dir {
		t.Fatalf("pkg %+v", cfg)
	}
	if strings.Join(cmd, " ") != "sh -c pwd" {
		t.Fatalf("cmd %v", cmd)
	}
	cfg, cmd, err = parseShellArgs([]string{"--user", "5.1.0.11", "i486", yamlPath, "id"})
	if err != nil || !cfg.User || strings.Join(cmd, " ") != "id" || cfg.Pkg != yamlPath {
		t.Fatalf("user shell: %+v %v %v", cfg, cmd, err)
	}
	if _, _, err := parseShellArgs([]string{"5.1.0.11", "all", yamlPath}); err == nil {
		t.Fatal("expected all rejected")
	}
	if _, _, err := parseShellArgs([]string{"5.1.0.11"}); err == nil {
		t.Fatal("expected missing arch")
	}
	if _, _, err := parseShellArgs([]string{"5.1.0.11", "i486"}); err == nil {
		t.Fatal("expected missing yaml")
	}
	if _, _, err := parseShellArgs([]string{"5.1.0.11", "i486", "uname", "-m"}); err == nil {
		t.Fatal("expected a yaml or spec")
	}
	cfg, cmd, err = parseShellArgs([]string{"5.1.0.11", "i486", yamlPath})
	if err != nil || len(cmd) != 0 || cfg.Arches[0] != "i486" || cfg.Pkg != yamlPath {
		t.Fatalf("%v %v %v", cfg, cmd, err)
	}
}

func TestValidAccountName(t *testing.T) {
	if !validAccountName("user") || !validAccountName("a.b-c_1") {
		t.Fatal("expected valid names")
	}
	for _, name := range []string{"", "1user", "user name", "user:name", strings.Repeat("a", 33)} {
		if validAccountName(name) {
			t.Fatalf("expected invalid %q", name)
		}
	}
}

func TestPrepareHostMounts(t *testing.T) {
	home := t.TempDir()
	if err := prepareHostMounts(home); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(simplybsCache(home))
	if err != nil || !st.IsDir() {
		t.Fatalf("simplybs cache: %v %v", st, err)
	}
}

func TestMerRootDir(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", "/tmp/xdg-cache")
	got := merRootDir("5.1.0.11", "i486")
	want := filepath.Join("/tmp/xdg-cache", "sfosbuild", "5.1.0.11", "i486", "m_root")
	if got != want {
		t.Fatalf("got %s want %s", got, want)
	}
	t.Setenv("XDG_CACHE_HOME", "")
	home := t.TempDir()
	t.Setenv("HOME", home)
	got = merRootDir("5.1.0.11", "aarch64")
	want = filepath.Join(home, ".cache", "sfosbuild", "5.1.0.11", "aarch64", "m_root")
	if got != want {
		t.Fatalf("HOME cache: got %s want %s", got, want)
	}
	dir, err := ensureMerRoot("5.1.0.11", "aarch64")
	if err != nil {
		t.Fatal(err)
	}
	if dir != want {
		t.Fatalf("ensure: %s want %s", dir, want)
	}
	st, err := os.Stat(dir)
	if err != nil || !st.IsDir() {
		t.Fatalf("mkdir: %v %v", st, err)
	}
}

func TestDockerShellArgs(t *testing.T) {
	wd := "/home/user/work/reversegearhead"
	pwd := wd + "/libreversegearhead"
	args := dockerShellArgs("sfosbuild:5.1.0.11-i486", "linux/386", "i486", wd, pwd, "/cache/m_root", "/home/user", "", []string{"uname", "-m"}, false)
	joined := strings.Join(args, " ")
	for _, want := range []string{
		"run --rm",
		"--platform linux/386",
		"-v /home/user/.cache/simplybs:/home/user/.cache/simplybs",
		"-v " + wd + ":" + wd,
		"-v /cache/m_root:/root",
		"-w " + pwd,
		"sfosbuild:5.1.0.11-i486 uname -m",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	if strings.Contains(joined, "-v /home/user:/home/user") {
		t.Fatalf("home must not be mounted: %s", joined)
	}
	if strings.Contains(joined, "/opt/_") {
		t.Fatalf("/opt/_ must not be mounted: %s", joined)
	}
	if strings.Contains(joined, " -t ") || strings.Contains(joined, "-it") {
		t.Fatal("no tty")
	}
	if !strings.Contains(joined, " -i ") && !strings.Contains(joined, "run --rm -i") {
		t.Fatalf("stdin should be attached: %s", joined)
	}
	if strings.Contains(joined, "HOST_USER") || strings.Contains(joined, "sfos-asuser") {
		t.Fatalf("shell should stay root without --user: %s", joined)
	}
	args = dockerShellArgs("sfosbuild:5.1.0.11-i486", "linux/386", "i486", wd, pwd, "/cache/m_root", "/home/user", "", nil, true)
	joined = strings.Join(args, " ")
	if !strings.Contains(joined, " -t") || !strings.HasSuffix(joined, " sh -i") {
		t.Fatalf("interactive sh: %s", joined)
	}

	args = dockerShellArgs("sfosbuild:5.1.0.11-i486", "linux/386", "i486", wd, pwd, "/cache/m_root", "/home/user", "/tmp/asuser.sh", []string{"uname", "-m"}, false)
	joined = strings.Join(args, " ")
	tagAt := strings.Index(joined, "sfosbuild:5.1.0.11-i486")
	userAt := strings.Index(joined, "/tmp/asuser.sh:/usr/bin/sfos-asuser.sh:ro")
	if userAt < 0 || tagAt < 0 || userAt > tagAt {
		t.Fatalf("asuser setup should precede the image: %s", joined)
	}
	for _, want := range []string{
		"-e HOST_USER=" + hostUserName(),
		"-e HOST_HOME=/home/user",
		"-e HOST_UID=",
		"-e HOST_GID=",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q in %s", want, joined)
		}
	}
	if !strings.HasSuffix(joined, "sh /usr/bin/sfos-asuser.sh uname -m") {
		t.Fatalf("user command: %s", joined)
	}
}

func TestParseDeployArgs(t *testing.T) {
	dir := t.TempDir()
	yamlPath := filepath.Join(dir, "rpm", "app.yaml")
	if err := os.MkdirAll(filepath.Dir(yamlPath), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yamlPath, []byte("Name: app\n"), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, host, err := parseDeployArgs([]string{"defaultuser@192.168.1.177", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if host != "defaultuser@192.168.1.177" || cfg.Project != dir || cfg.Pkg != yamlPath {
		t.Fatalf("%q %+v", host, cfg)
	}
	if cfg.Output != filepath.Join(dir, "rpms") {
		t.Fatalf("output %s", cfg.Output)
	}
	if cfg.InPlace {
		t.Fatal("deploy should pack git HEAD unless --in-place is set")
	}
	cfg, _, err = parseDeployArgs([]string{"--in-place", "defaultuser@192.168.1.177", yamlPath})
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.InPlace {
		t.Fatal("deploy --in-place")
	}
	if _, _, err := parseDeployArgs([]string{"nohost", yamlPath}); err == nil {
		t.Fatal("expected user@host error")
	}
	if _, _, err := parseDeployArgs([]string{"user@host"}); err == nil {
		t.Fatal("expected missing yaml")
	}
	if _, _, err := parseDeployArgs([]string{"user@host", dir}); err == nil {
		t.Fatal("expected a directory to fail")
	}
}

func TestRemoteVersion(t *testing.T) {
	release := `NAME="Sailfish OS"
VERSION_ID=5.1.0.11
SAILFISH_BUILD=11
`
	if got := osReleaseField(release, "VERSION_ID"); got != "5.1.0.11" {
		t.Fatalf("VERSION_ID=%q", got)
	}
	if got := versionFromProbe("4.5.0.19\n", release); got != "4.5.0.19" {
		t.Fatalf("override=%q", got)
	}
	if got := versionFromProbe("not-a-version\n", release); got != "5.1.0.11" {
		t.Fatalf("invalid override=%q", got)
	}
	if got := versionFromProbe("", release); got != "5.1.0.11" {
		t.Fatalf("no override=%q", got)
	}
}

func TestParseRPMFilename(t *testing.T) {
	name, ver, rel, arch, ok := parseRPMFilename("sailfish-components-gallery-qt5-1.3.0-1.aarch64.rpm")
	if !ok || name != "sailfish-components-gallery-qt5" || ver != "1.3.0" || rel != "1" || arch != "aarch64" {
		t.Fatalf("got %q %q %q %q ok=%v", name, ver, rel, arch, ok)
	}
	name, _, _, _, ok = parseRPMFilename("pkg-debuginfo-1.0-1.aarch64.rpm")
	if !ok || name != "pkg-debuginfo" {
		t.Fatalf("debuginfo name %q ok=%v", name, ok)
	}
	if _, _, _, _, ok = parseRPMFilename("pkg-1.0.rpm"); ok {
		t.Fatal("expected incomplete filename to fail")
	}
}

func TestFindDeployRPMs(t *testing.T) {
	dir := t.TempDir()
	if _, err := findDeployRPMs(dir, "pkg", "1.0", "aarch64"); err == nil {
		t.Fatal("expected empty dir error")
	}
	write := func(name string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	main := write("pkg-1.0-1.aarch64.rpm")
	devel := write("pkg-devel-1.0-1.aarch64.rpm")
	doc := write("pkg-doc-1.0-1.noarch.rpm")
	ts := write("pkg-ts-devel-1.0-1.aarch64.rpm")
	debuginfo := write("pkg-debuginfo-1.0-1.aarch64.rpm")
	debugsource := write("pkg-debugsource-1.0-1.aarch64.rpm")
	write("pkg-1.0-1.i486.rpm")
	write("pkg-1-1.aarch64.rpm")
	write("pkg-1.0-1.src.rpm")
	write("other-1.0-1.aarch64.rpm")

	got, err := findDeployRPMs(dir, "pkg", "1.0", "aarch64")
	want := []string{main, devel, doc, ts, debuginfo, debugsource}
	if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got %q\nwant %q\nerr %v", got, want, err)
	}

	galleryDir := t.TempDir()
	galleryMain := filepath.Join(galleryDir, "sailfish-components-gallery-qt5-1.3.0-1.aarch64.rpm")
	galleryTS := filepath.Join(galleryDir, "sailfish-components-gallery-qt5-ts-devel-1.3.0-1.aarch64.rpm")
	if err := os.WriteFile(galleryMain, []byte("main"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(galleryTS, []byte("ts"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = findDeployRPMs(galleryDir, "sailfish-components-gallery-qt5", "1.3.0", "aarch64")
	want = []string{galleryMain, galleryTS}
	if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("gallery: got %q want %q err %v", got, want, err)
	}

	rel2 := write("pkg-1.0-2.aarch64.rpm")
	rel2devel := write("pkg-devel-1.0-2.aarch64.rpm")
	rel2debug := write("pkg-debuginfo-1.0-2.aarch64.rpm")
	past := time.Now().Add(-2 * time.Hour)
	for _, name := range []string{
		"pkg-1.0-1.aarch64.rpm",
		"pkg-devel-1.0-1.aarch64.rpm",
		"pkg-doc-1.0-1.noarch.rpm",
		"pkg-ts-devel-1.0-1.aarch64.rpm",
		"pkg-debuginfo-1.0-1.aarch64.rpm",
		"pkg-debugsource-1.0-1.aarch64.rpm",
	} {
		if err := os.Chtimes(filepath.Join(dir, name), past, past); err != nil {
			t.Fatal(err)
		}
	}
	got, err = findDeployRPMs(dir, "pkg", "1.0", "aarch64")
	want = []string{rel2, rel2devel, rel2debug}
	if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("release: got %q want %q err %v", got, want, err)
	}

	noarchDir := t.TempDir()
	noarch := filepath.Join(noarchDir, "data-2.0-1.noarch.rpm")
	if err := os.WriteFile(noarch, []byte("data"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noarchDir, "data-2.0-1.i486.rpm"), []byte("wrong"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = findDeployRPMs(noarchDir, "data", "2.0", "aarch64")
	want = []string{noarch}
	if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("noarch: got %q want %q err %v", got, want, err)
	}
	archSpecific := filepath.Join(noarchDir, "data-2.0-1.aarch64.rpm")
	if err := os.WriteFile(archSpecific, []byte("bin"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = findDeployRPMs(noarchDir, "data", "2.0", "aarch64")
	want = []string{archSpecific}
	if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("arch over noarch: got %q want %q err %v", got, archSpecific, err)
	}
}

func TestUsage(t *testing.T) {
	var b strings.Builder
	usage(&b)
	s := b.String()
	for _, want := range []string{
		"sfosbuild shell",
		"<yaml> [command...]",
		"BuildRequires",
		".sfosbuild/",
		".sfosbuild/image/*.sh",
		"-v $wd:$wd",
		"-v m_root:/root",
		"-w $PWD",
		"sfosbuild build",
		"sfosbuild deploy",
		"--in-place",
		"--source",
		"--network",
		"--user",
		"passwordless sudo",
		"simplybs",
		"--stamp",
		"unless --network",
		"device ~/.sfosbuild-os-version",
		"--network=none",
		"<prefix>_<workspace>",
		"release repositories",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("help missing %q", want)
		}
	}
}

func TestPatchRelease(t *testing.T) {
	suffix := "20261115091703.482"
	for _, release := range []string{"1", "1.2", "1%{?dist}"} {
		in := "Version: 1.2.3\nRelease: " + release + "\n"
		got, err := patchRelease(in, suffix)
		if err != nil {
			t.Fatal(err)
		}
		if specField(got, "Version") != "1.2.3" {
			t.Fatalf("version changed: %q", got)
		}
		if specField(got, "Release") != release+"."+suffix {
			t.Fatalf("release %q -> %q", release, specField(got, "Release"))
		}
	}

	spec := "" +
		"Name: demo\n" +
		"Version: 1.2.3\n" +
		"Release:        1\n" +
		"# Release: 9\n" +
		"%package libs\n" +
		"Release: 2\n" +
		"%changelog\n" +
		"* Sun Nov 15 2026 Name - 1.2.3-1\n" +
		"- kept the Release field in the note\n"
	got, err := patchRelease(spec, suffix)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Release:        1."+suffix+"\n") {
		t.Fatalf("spacing lost:\n%s", got)
	}
	if !strings.Contains(got, "# Release: 9\n") {
		t.Fatalf("comment changed:\n%s", got)
	}
	if !strings.Contains(got, "Release: 2."+suffix+"\n") {
		t.Fatalf("subpackage release:\n%s", got)
	}
	if !strings.Contains(got, "- kept the Release field in the note\n") {
		t.Fatalf("changelog changed:\n%s", got)
	}
	if strings.Count(got, suffix) != 2 {
		t.Fatalf("suffix count:\n%s", got)
	}

	commented, err := patchRelease("Release: 92 # do not bump it.\n", suffix)
	if err != nil {
		t.Fatal(err)
	}
	if commented != "Release: 92."+suffix+" # do not bump it.\n" {
		t.Fatalf("commented release: %q", commented)
	}
	if specField(commented, "Release") != "92."+suffix {
		t.Fatalf("commented specField %q", specField(commented, "Release"))
	}
	spaced, err := patchRelease("Release:        92 # keep\n", suffix)
	if err != nil {
		t.Fatal(err)
	}
	if spaced != "Release:        92."+suffix+" # keep\n" {
		t.Fatalf("spaced comment: %q", spaced)
	}
	tight, err := patchRelease("Release: 92#nospace\n", suffix)
	if err != nil {
		t.Fatal(err)
	}
	if tight != "Release: 92."+suffix+"#nospace\n" {
		t.Fatalf("tight comment: %q", tight)
	}
	if _, err := patchRelease("Name: demo\nVersion: 1\nRelease: # 1\n", suffix); err == nil {
		t.Fatal("comment-only Release value should fail")
	}
	if specField(got, "Version") != "1.2.3" {
		t.Fatalf("version %q", specField(got, "Version"))
	}

	if _, err := patchRelease("Name: demo\nVersion: 1\n# Release: 1\n", suffix); err == nil {
		t.Fatal("comment-only Release should fail")
	}
	if _, err := patchRelease("Name: demo\nVersion: 1\n", suffix); err == nil {
		t.Fatal("missing Release should fail")
	}

	plain := "Version: 1.0\nRelease: 1\n"
	ver := patchVersion(plain, "9.9")
	if ver != "Version:    9.9\nRelease: 1\n" {
		t.Fatalf("patchVersion rewrote release: %q", ver)
	}
	if strings.Contains(ver, suffix) {
		t.Fatalf("patchVersion contains the suffix: %q", ver)
	}
}

func TestPrepareStageReleaseSuffix(t *testing.T) {
	dir := t.TempDir()
	spec := "Name: demo\nVersion: 1.0\nRelease: 1\n"
	specPath := filepath.Join(dir, "demo.spec")
	if err := os.WriteFile(specPath, []byte(spec), 0644); err != nil {
		t.Fatal(err)
	}
	top, _, cleanup, err := prepareStage(specPath, spec, "demo", "1.0", "", "20261115091703.482")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, err := os.ReadFile(filepath.Join(top, "SPECS", "demo.spec"))
	if err != nil {
		t.Fatal(err)
	}
	if specField(string(body), "Release") != "1.20261115091703.482" {
		t.Fatalf("staged release %q", specField(string(body), "Release"))
	}
	if specField(string(body), "Version") != "1.0" {
		t.Fatalf("staged version %q", body)
	}

	top, _, cleanup, err = prepareStage(specPath, spec, "demo", "1.0", "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	body, err = os.ReadFile(filepath.Join(top, "SPECS", "demo.spec"))
	if err != nil {
		t.Fatal(err)
	}
	if specField(string(body), "Release") != "1" {
		t.Fatalf("unstamped release %q", specField(string(body), "Release"))
	}
}

func gitAt(t *testing.T, dir, date string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	env := append(os.Environ(),
		"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
	)
	if date != "" {
		env = append(env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	}
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s", args, out)
	}
}

func TestReleaseStamp(t *testing.T) {
	t.Setenv("SFOSBUILD_RELEASE_COMMIT", "")
	dir := t.TempDir()
	gitAt(t, dir, "", "init")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, "", "add", "f")
	gitAt(t, dir, "2026-11-15 09:17:03 +0000", "commit", "-m", "init")

	got, err := releaseStamp(dir, "5.1.0.11")
	if err != nil {
		t.Fatal(err)
	}
	if got != "20261115091703.1.5.1.0.11" {
		t.Fatalf("stamp %q", got)
	}

	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("dirty\n"), 0644); err != nil {
		t.Fatal(err)
	}
	got, err = releaseStamp(dir, "5.1.0.11")
	if err != nil {
		t.Fatal(err)
	}
	if got != "20261115091703.1.5.1.0.11" {
		t.Fatalf("dirty tree changed stamp to %q", got)
	}
}

func TestReleaseStampParent(t *testing.T) {
	t.Setenv("SFOSBUILD_RELEASE_COMMIT", "")
	dir := t.TempDir()
	gitAt(t, dir, "", "init")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, "", "add", "f")
	gitAt(t, dir, "2026-11-15 09:17:03 +0000", "commit", "-m", "first")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, "", "add", "f")
	gitAt(t, dir, "2026-11-15 11:04:22 +0000", "commit", "-m", "second")

	head, err := releaseStamp(dir, "5.1.0.11")
	if err != nil {
		t.Fatal(err)
	}
	if head != "20261115110422.2.5.1.0.11" {
		t.Fatalf("HEAD stamp %q", head)
	}

	cmd := exec.Command("git", "-C", dir, "rev-parse", "HEAD~1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SFOSBUILD_RELEASE_COMMIT", strings.TrimSpace(string(out)))
	got, err := releaseStamp(dir, "5.1.0.11")
	if err != nil {
		t.Fatal(err)
	}
	if got != "20261115091703.1.5.1.0.11" {
		t.Fatalf("parent stamp %q", got)
	}
}

func TestReleaseStampShallow(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "protocol.file.allow")
	t.Setenv("GIT_CONFIG_VALUE_0", "always")
	t.Setenv("SFOSBUILD_RELEASE_COMMIT", "")

	root := t.TempDir()
	src := filepath.Join(root, "src")
	shallow := filepath.Join(root, "shallow")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	gitAt(t, src, "", "init")
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, src, "", "add", "f")
	gitAt(t, src, "2026-11-15 09:17:03 +0000", "commit", "-m", "first")
	if err := os.WriteFile(filepath.Join(src, "f"), []byte("b\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, src, "", "add", "f")
	gitAt(t, src, "2026-11-15 11:04:22 +0000", "commit", "-m", "second")

	if _, err := releaseStamp(src, "5.1.0.11"); err != nil {
		t.Fatal(err)
	}
	gitAt(t, root, "", "clone", "--depth", "1", "file://"+src, shallow)
	_, err := releaseStamp(shallow, "5.1.0.11")
	if err == nil || !strings.Contains(err.Error(), "shallow") {
		t.Fatalf("shallow: %v", err)
	}
}

func TestReleaseStampOSVersion(t *testing.T) {
	for _, v := range []string{"", "5.1", "5.1.0", "latest", "5.1.0.11-1"} {
		if _, err := releaseStamp(t.TempDir(), v); err == nil || !strings.Contains(err.Error(), "x.x.x.x") {
			t.Fatalf("version %q: %v", v, err)
		}
	}

	t.Setenv("SFOSBUILD_RELEASE_COMMIT", "")
	dir := t.TempDir()
	gitAt(t, dir, "", "init")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("a\n"), 0644); err != nil {
		t.Fatal(err)
	}
	gitAt(t, dir, "", "add", "f")
	gitAt(t, dir, "2026-11-15 09:17:03 +0000", "commit", "-m", "init")

	older, err := releaseStamp(dir, "4.6.0.15")
	if err != nil {
		t.Fatal(err)
	}
	newer, err := releaseStamp(dir, "5.1.0.11")
	if err != nil {
		t.Fatal(err)
	}
	if older != "20261115091703.1.4.6.0.15" || newer != "20261115091703.1.5.1.0.11" {
		t.Fatalf("stamps %q %q", older, newer)
	}
	// Same commit: a newer OS sorts after an older one, and after a stamp
	// from before the OS version was included, so the rebuild updates it.
	if cmpNumericRelease("20261115091703.1", older) >= 0 {
		t.Fatalf("old stamp not older than %q", older)
	}
	if cmpNumericRelease(older, newer) >= 0 {
		t.Fatalf("%q not older than %q", older, newer)
	}
	if cmpNumericRelease("20261115091703.1.5.1.0.9", "20261115091703.1.5.1.0.11") >= 0 {
		t.Fatal("5.1.0.9 not older than 5.1.0.11")
	}
	// A newer commit still wins on an older OS.
	if cmpNumericRelease(newer, "20261115110422.2.4.6.0.15") >= 0 {
		t.Fatal("newer commit on an older OS did not sort newer")
	}
}

// cmpNumericRelease compares dotted numeric release suffixes the way
// rpmvercmp does: each component is a number, and a longer suffix is newer.
func cmpNumericRelease(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := len(as)
	if len(bs) < n {
		n = len(bs)
	}
	for i := 0; i < n; i++ {
		av, _ := strconv.Atoi(as[i])
		bv, _ := strconv.Atoi(bs[i])
		if av != bv {
			return av - bv
		}
	}
	return len(as) - len(bs)
}
