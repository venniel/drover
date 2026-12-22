package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOptionsDefaults(t *testing.T) {
	dir := t.TempDir()
	opts := loadOptions(filepath.Join(dir, optionsFilename))

	if opts.Core != coreSingBox {
		t.Errorf("Core = %v, want sing-box", opts.Core)
	}
	if want := filepath.Join(dir, "sing-box.exe"); opts.SBExe != want {
		t.Errorf("SBExe = %q, want %q", opts.SBExe, want)
	}
	if opts.SBConfigFile != "config.json" {
		t.Errorf("SBConfigFile = %q, want config.json", opts.SBConfigFile)
	}
	if want := filepath.Join(dir, "mihomo.exe"); opts.MihomoExe != want {
		t.Errorf("MihomoExe = %q, want %q", opts.MihomoExe, want)
	}
	if want := filepath.Join(dir, "config.yaml"); opts.MihomoConfigFile != want {
		t.Errorf("MihomoConfigFile = %q, want %q", opts.MihomoConfigFile, want)
	}
	if want := filepath.Join(dir, "concord.exe"); opts.ConcordExe != want {
		t.Errorf("ConcordExe = %q, want %q", opts.ConcordExe, want)
	}
	if want := filepath.Join(dir, "config.yaml"); opts.ConcordConfigFile != want {
		t.Errorf("ConcordConfigFile = %q, want %q", opts.ConcordConfigFile, want)
	}
	if opts.SystemProxyAuto {
		t.Error("SystemProxyAuto should default to false")
	}
	if opts.TunStartMode != tsmOff {
		t.Errorf("TunStartMode = %v, want off", opts.TunStartMode)
	}
	if opts.SelectorMenuLayout != smlAuto {
		t.Errorf("SelectorMenuLayout = %v, want auto", opts.SelectorMenuLayout)
	}
}

func TestLoadOptionsValues(t *testing.T) {
	dir := t.TempDir()
	ini := filepath.Join(dir, optionsFilename)
	content := "[" + optionsSection + "]\r\n" +
		"core = mihomo\r\n" +
		"sing-box-exe = core\\sing-box.exe\r\n" +
		"sing-box-config-file = profile.json\r\n" +
		"mihomo-exe = mcore\\mihomo.exe\r\n" +
		"mihomo-config-file = mihomo.yaml\r\n" +
		"tun-start-mode = on\r\n" +
		"system-proxy-auto = 1\r\n" +
		"selector-menu-layout = nested\r\n" +
		"log-file = controller.log\r\n"
	if err := os.WriteFile(ini, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := loadOptions(ini)
	if opts.Core != coreMihomo {
		t.Errorf("Core = %v, want mihomo", opts.Core)
	}
	if want := filepath.Join(dir, "core", "sing-box.exe"); opts.SBExe != want {
		t.Errorf("SBExe = %q, want %q", opts.SBExe, want)
	}
	if opts.SBConfigFile != "profile.json" {
		t.Errorf("SBConfigFile = %q", opts.SBConfigFile)
	}
	if want := filepath.Join(dir, "mcore", "mihomo.exe"); opts.MihomoExe != want {
		t.Errorf("MihomoExe = %q, want %q", opts.MihomoExe, want)
	}
	if want := filepath.Join(dir, "mihomo.yaml"); opts.MihomoConfigFile != want {
		t.Errorf("MihomoConfigFile = %q, want %q", opts.MihomoConfigFile, want)
	}
	if opts.TunStartMode != tsmOn {
		t.Errorf("TunStartMode = %v, want on", opts.TunStartMode)
	}
	if !opts.SystemProxyAuto {
		t.Error("SystemProxyAuto should be true")
	}
	if opts.SelectorMenuLayout != smlNested {
		t.Errorf("SelectorMenuLayout = %v, want nested", opts.SelectorMenuLayout)
	}
	if opts.LogFile != filepath.Join(dir, "controller.log") {
		t.Errorf("LogFile = %q", opts.LogFile)
	}
}

func TestLoadOptionsRelativeConfigResolution(t *testing.T) {
	dir := t.TempDir()
	ini := filepath.Join(dir, optionsFilename)
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ini, []byte("["+optionsSection+"]\nsing-box-config-file = config.json\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := loadOptions(ini)
	if want := filepath.Join(dir, "config.json"); opts.SBConfigFile != want {
		t.Errorf("SBConfigFile = %q, want %q", opts.SBConfigFile, want)
	}

	coreDir := filepath.Join(dir, "core")
	if err := os.Mkdir(coreDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coreDir, "config.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "config.json")); err != nil {
		t.Fatal(err)
	}
	iniText := "[" + optionsSection + "]\nsing-box-exe = " + filepath.Join(coreDir, "sing-box.exe") + "\nsing-box-config-file = config.json\n"
	if err := os.WriteFile(ini, []byte(iniText), 0o644); err != nil {
		t.Fatal(err)
	}

	opts = loadOptions(ini)
	if want := filepath.Join(coreDir, "config.json"); opts.SBConfigFile != want {
		t.Errorf("SBConfigFile = %q, want %q", opts.SBConfigFile, want)
	}
}

func TestSaveOptionsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	ini := filepath.Join(dir, optionsFilename)
	original := "\uFEFF; keep me\r\n[" + optionsSection + "]\r\n" +
		"sandbox = keep\r\n" +
		"sing-box-exe = old\\sing-box.exe\r\n" +
		"sing-box-config-file = old.json\r\n" +
		"selector-menu-layout = auto\r\n" +
		"system-proxy-auto = 1\r\n"
	if err := os.WriteFile(ini, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	paths := corePaths{
		SBExe:            filepath.Join(dir, "core", "sing-box.exe"),
		SBConfigFile:     filepath.Join(dir, "new.json"),
		MihomoExe:        filepath.Join(dir, "mcore", "mihomo.exe"),
		MihomoConfigFile: filepath.Join(dir, "config.yaml"),
	}
	if err := saveOptions(ini, coreMihomo, paths, smlFlat); err != nil {
		t.Fatal(err)
	}

	text, _, ok := readTextLines(ini)
	if !ok {
		t.Fatal("ini not readable after save")
	}
	joined := strings.Join(text, "\n")
	if !strings.Contains(joined, "; keep me") {
		t.Error("comment was not preserved")
	}

	raw, err := os.ReadFile(ini)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) < 3 || raw[0] != 0xEF || raw[1] != 0xBB || raw[2] != 0xBF {
		t.Error("BOM was not preserved")
	}

	opts := loadOptions(ini)
	if opts.Core != coreMihomo {
		t.Errorf("Core = %v, want mihomo", opts.Core)
	}
	if opts.SBExe != paths.SBExe {
		t.Errorf("SBExe = %q, want %q", opts.SBExe, paths.SBExe)
	}
	if opts.SBConfigFile != paths.SBConfigFile {
		t.Errorf("SBConfigFile = %q, want %q", opts.SBConfigFile, paths.SBConfigFile)
	}
	if opts.MihomoExe != paths.MihomoExe {
		t.Errorf("MihomoExe = %q, want %q", opts.MihomoExe, paths.MihomoExe)
	}
	if opts.MihomoConfigFile != paths.MihomoConfigFile {
		t.Errorf("MihomoConfigFile = %q, want %q", opts.MihomoConfigFile, paths.MihomoConfigFile)
	}
	if opts.SelectorMenuLayout != smlFlat {
		t.Errorf("SelectorMenuLayout = %v, want flat", opts.SelectorMenuLayout)
	}
	if !opts.SystemProxyAuto {
		t.Error("unrelated settings should survive saveOptions")
	}
}

func TestSaveToggleStates(t *testing.T) {
	dir := t.TempDir()
	ini := filepath.Join(dir, optionsFilename)
	original := "; keep me\r\n[" + optionsSection + "]\r\n" +
		"core = mihomo\r\n" +
		"tun-start-mode = off\r\n" +
		"system-proxy-auto = 0\r\n"
	if err := os.WriteFile(ini, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := saveTunState(ini, true); err != nil {
		t.Fatal(err)
	}
	if err := saveSystemProxyState(ini, true); err != nil {
		t.Fatal(err)
	}

	opts := loadOptions(ini)
	if opts.TunStartMode != tsmOn {
		t.Errorf("TunStartMode = %v, want on", opts.TunStartMode)
	}
	if !opts.SystemProxyAuto {
		t.Error("SystemProxyAuto should be true")
	}
	if opts.Core != coreMihomo {
		t.Error("core selection must survive toggle saves")
	}

	if err := saveTunState(ini, false); err != nil {
		t.Fatal(err)
	}
	opts = loadOptions(ini)
	if opts.TunStartMode != tsmOff {
		t.Errorf("TunStartMode = %v, want off", opts.TunStartMode)
	}
	if !opts.SystemProxyAuto {
		t.Error("saving the TUN state must not change the system proxy state")
	}

	lines, _, ok := readTextLines(ini)
	if !ok || !strings.Contains(strings.Join(lines, "\n"), "; keep me") {
		t.Error("comments should survive toggle saves")
	}
}

func TestParseHelpers(t *testing.T) {
	for _, value := range []string{"1", "true", "YES", " on "} {
		if !parseBool(value, false) {
			t.Errorf("parseBool(%q) = false, want true", value)
		}
	}
	for _, value := range []string{"0", "false", "No", "off"} {
		if parseBool(value, true) {
			t.Errorf("parseBool(%q) = true, want false", value)
		}
	}
	if !parseBool("garbage", true) || parseBool("garbage", false) {
		t.Error("parseBool should return the fallback for unknown values")
	}

	if parseTunStartMode("on") != tsmOn || parseTunStartMode("off") != tsmOff || parseTunStartMode("") != tsmOff {
		t.Error("parseTunStartMode mismatch")
	}
	if parseTunStartMode("garbage") != tsmOn {
		t.Error("parseTunStartMode should treat unknown values as on")
	}

	cases := map[string]selectorMenuLayout{
		"flat":    smlFlat,
		"nested":  smlNested,
		"auto":    smlAuto,
		"unknown": smlAuto,
	}
	for value, want := range cases {
		if got := parseSelectorMenuLayout(value); got != want {
			t.Errorf("parseSelectorMenuLayout(%q) = %v, want %v", value, got, want)
		}
	}
	if layoutToValue(smlFlat) != "flat" || layoutToValue(smlNested) != "nested" || layoutToValue(smlAuto) != "auto" {
		t.Error("layoutToValue mismatch")
	}

	if parseCoreKind("mihomo") != coreMihomo || parseCoreKind(" MIHOMO ") != coreMihomo {
		t.Error("parseCoreKind should recognize mihomo case-insensitively")
	}
	if parseCoreKind("concord") != coreConcord || parseCoreKind(" CONCORD ") != coreConcord {
		t.Error("parseCoreKind should recognize concord case-insensitively")
	}
	if parseCoreKind("sing-box") != coreSingBox || parseCoreKind("") != coreSingBox || parseCoreKind("unknown") != coreSingBox {
		t.Error("parseCoreKind should default to sing-box")
	}
	if coreKindToValue(coreMihomo) != "mihomo" || coreKindToValue(coreSingBox) != "sing-box" ||
		coreKindToValue(coreConcord) != "concord" {
		t.Error("coreKindToValue mismatch")
	}

	if got := includeTrailingPathDelimiter(`C:\core`); got != `C:\core\` {
		t.Errorf("includeTrailingPathDelimiter = %q", got)
	}
	if got := includeTrailingPathDelimiter(`C:\core\`); got != `C:\core\` {
		t.Errorf("includeTrailingPathDelimiter = %q", got)
	}
	if got := includeTrailingPathDelimiter(""); got != string(os.PathSeparator) {
		t.Errorf("includeTrailingPathDelimiter(\"\") = %q", got)
	}
}

func TestXrayOptions(t *testing.T) {
	dir := t.TempDir()
	defaults := loadOptions(filepath.Join(dir, optionsFilename))
	if defaults.XrayExe != filepath.Join(dir, "xray.exe") {
		t.Errorf("XrayExe default = %q", defaults.XrayExe)
	}
	if defaults.XrayConfigFile != filepath.Join(dir, "xray.json") {
		t.Errorf("XrayConfigFile default = %q", defaults.XrayConfigFile)
	}
	if defaults.coreExe(coreXray) != defaults.XrayExe || defaults.coreConfigFile(coreXray) != defaults.XrayConfigFile {
		t.Error("coreExe/coreConfigFile should resolve xray options")
	}

	ini := filepath.Join(dir, optionsFilename)
	content := "[" + optionsSection + "]\n" +
		"core = xray\n" +
		"xray-exe = xcore\\xray.exe\n" +
		"xray-config-file = xray-config.json\n"
	if err := os.WriteFile(ini, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := loadOptions(ini)
	if opts.Core != coreXray {
		t.Errorf("Core = %v, want xray", opts.Core)
	}
	if want := filepath.Join(dir, "xcore", "xray.exe"); opts.XrayExe != want {
		t.Errorf("XrayExe = %q, want %q", opts.XrayExe, want)
	}
	if want := filepath.Join(dir, "xray-config.json"); opts.XrayConfigFile != want {
		t.Errorf("XrayConfigFile = %q, want %q", opts.XrayConfigFile, want)
	}

	paths := corePaths{
		SBExe:            filepath.Join(dir, "sb.exe"),
		SBConfigFile:     filepath.Join(dir, "sb.json"),
		MihomoExe:        filepath.Join(dir, "mh.exe"),
		MihomoConfigFile: filepath.Join(dir, "mh.yaml"),
		XrayExe:          filepath.Join(dir, "xr.exe"),
		XrayConfigFile:   filepath.Join(dir, "xr.json"),
	}
	if err := saveOptions(ini, coreXray, paths, smlAuto); err != nil {
		t.Fatal(err)
	}
	opts = loadOptions(ini)
	if opts.Core != coreXray || opts.XrayExe != paths.XrayExe || opts.XrayConfigFile != paths.XrayConfigFile {
		t.Errorf("round trip xray options = %+v", opts)
	}

	if parseCoreKind("xray") != coreXray || parseCoreKind(" XRAY ") != coreXray {
		t.Error("parseCoreKind should recognize xray case-insensitively")
	}
	if coreKindToValue(coreXray) != "xray" || coreXray.String() != "xray" {
		t.Error("xray core kind value mismatch")
	}
}

func TestConcordOptions(t *testing.T) {
	dir := t.TempDir()
	defaults := loadOptions(filepath.Join(dir, optionsFilename))
	if defaults.ConcordExe != filepath.Join(dir, "concord.exe") {
		t.Errorf("ConcordExe default = %q", defaults.ConcordExe)
	}
	if defaults.ConcordConfigFile != filepath.Join(dir, "config.yaml") {
		t.Errorf("ConcordConfigFile default = %q", defaults.ConcordConfigFile)
	}
	if defaults.coreExe(coreConcord) != defaults.ConcordExe ||
		defaults.coreConfigFile(coreConcord) != defaults.ConcordConfigFile {
		t.Error("coreExe/coreConfigFile should resolve concord options")
	}

	ini := filepath.Join(dir, optionsFilename)
	content := "[" + optionsSection + "]\n" +
		"core = concord\n" +
		"concord-exe = ccore\\concord.exe\n" +
		"concord-config-file = concord.yaml\n"
	if err := os.WriteFile(ini, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	opts := loadOptions(ini)
	if opts.Core != coreConcord {
		t.Errorf("Core = %v, want concord", opts.Core)
	}
	if want := filepath.Join(dir, "ccore", "concord.exe"); opts.ConcordExe != want {
		t.Errorf("ConcordExe = %q, want %q", opts.ConcordExe, want)
	}
	if want := filepath.Join(dir, "concord.yaml"); opts.ConcordConfigFile != want {
		t.Errorf("ConcordConfigFile = %q, want %q", opts.ConcordConfigFile, want)
	}

	paths := corePaths{
		ConcordExe:        filepath.Join(dir, "c.exe"),
		ConcordConfigFile: filepath.Join(dir, "c.yaml"),
	}
	if err := saveOptions(ini, coreConcord, paths, smlAuto); err != nil {
		t.Fatal(err)
	}
	opts = loadOptions(ini)
	if opts.Core != coreConcord || opts.ConcordExe != paths.ConcordExe ||
		opts.ConcordConfigFile != paths.ConcordConfigFile {
		t.Errorf("round trip concord options = %+v", opts)
	}
}

func TestINIHelpers(t *testing.T) {
	lines := []string{
		"; comment",
		"[other]",
		"key=value",
		"[" + optionsSection + "]",
		"quoted = \" hello \"",
		"single = 'x'",
		"# inline comment line",
	}

	if v, ok := iniGet(lines, optionsSection, "quoted"); !ok || v != "hello" {
		t.Errorf("quoted value = %q, %v", v, ok)
	}
	if v, ok := iniGet(lines, optionsSection, "single"); !ok || v != "x" {
		t.Errorf("single-quoted value = %q, %v", v, ok)
	}
	if _, ok := iniGet(lines, optionsSection, "key"); ok {
		t.Error("key from another section should not be found")
	}
	if v, ok := iniGet(lines, "OTHER", "KEY"); !ok || v != "value" {
		t.Errorf("section/key matching should be case-insensitive, got %q, %v", v, ok)
	}

	updated := iniSet(lines, optionsSection, "quoted", "new")
	if v, _ := iniGet(updated, optionsSection, "quoted"); v != "new" {
		t.Errorf("iniSet update failed, got %q", v)
	}
	if !strings.Contains(strings.Join(updated, "\n"), "; comment") {
		t.Error("iniSet should keep unrelated lines")
	}

	added := iniSet(updated, optionsSection, "brand-new", "1")
	if v, ok := iniGet(added, optionsSection, "brand-new"); !ok || v != "1" {
		t.Errorf("iniSet insert failed, got %q, %v", v, ok)
	}
	if len(added) != len(updated)+1 {
		t.Errorf("iniSet should append one line, got %d lines (was %d)", len(added), len(updated))
	}

	created := iniSet(nil, optionsSection, "core", `mihomo`)
	if v, ok := iniGet(created, optionsSection, "core"); !ok || v != `mihomo` {
		t.Errorf("iniSet on empty file failed, got %q, %v", v, ok)
	}
}
