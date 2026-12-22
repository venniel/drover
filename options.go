package main

import (
	"os"
	"path/filepath"
	"strings"
)

const (
	optionsFilename = "drover.ini"
	optionsSection  = "drover"
)

type tunStartMode int

const (
	tsmOn tunStartMode = iota
	tsmOff
)

type selectorMenuLayout int

const (
	smlAuto selectorMenuLayout = iota
	smlFlat
	smlNested
)

type appOptions struct {
	Core               coreKind
	SBExe              string
	SBConfigFile       string
	MihomoExe          string
	MihomoConfigFile   string
	XrayExe            string
	XrayConfigFile     string
	ConcordExe         string
	ConcordConfigFile  string
	SystemProxyAuto    bool
	TunStartMode       tunStartMode
	SelectorMenuLayout selectorMenuLayout
	LogFile            string
}

func (o appOptions) coreExe(kind coreKind) string {
	switch kind {
	case coreMihomo:
		return o.MihomoExe
	case coreXray:
		return o.XrayExe
	case coreConcord:
		return o.ConcordExe
	}
	return o.SBExe
}

func (o appOptions) coreConfigFile(kind coreKind) string {
	switch kind {
	case coreMihomo:
		return o.MihomoConfigFile
	case coreXray:
		return o.XrayConfigFile
	case coreConcord:
		return o.ConcordConfigFile
	}
	return o.SBConfigFile
}

type corePaths struct {
	SBExe             string
	SBConfigFile      string
	MihomoExe         string
	MihomoConfigFile  string
	XrayExe           string
	XrayConfigFile    string
	ConcordExe        string
	ConcordConfigFile string
}

func loadOptions(filename string) appOptions {
	currentDir := filepath.Dir(filename) + string(os.PathSeparator)
	opts := appOptions{
		Core:               coreSingBox,
		SBExe:              currentDir + "sing-box.exe",
		SBConfigFile:       "config.json",
		MihomoExe:          filepath.Join(currentDir, "mihomo.exe"),
		MihomoConfigFile:   filepath.Join(currentDir, "config.yaml"),
		XrayExe:            filepath.Join(currentDir, "xray.exe"),
		XrayConfigFile:     filepath.Join(currentDir, "xray.json"),
		ConcordExe:         filepath.Join(currentDir, "concord.exe"),
		ConcordConfigFile:  filepath.Join(currentDir, "config.yaml"),
		SystemProxyAuto:    false,
		TunStartMode:       tsmOff,
		SelectorMenuLayout: smlAuto,
	}

	lines, _, ok := readTextLines(filename)
	if !ok {
		return opts
	}

	if value, found := iniGet(lines, optionsSection, "core"); found {
		opts.Core = parseCoreKind(value)
	}
	if value, found := iniGet(lines, optionsSection, "sing-box-exe"); found {
		opts.SBExe = resolveCoreExe(value, currentDir, "sing-box.exe")
	}
	if value, found := iniGet(lines, optionsSection, "mihomo-exe"); found {
		opts.MihomoExe = resolveOptionPath(currentDir, value, "mihomo.exe")
	}
	if value, found := iniGet(lines, optionsSection, "xray-exe"); found {
		opts.XrayExe = resolveOptionPath(currentDir, value, "xray.exe")
	}
	if value, found := iniGet(lines, optionsSection, "concord-exe"); found {
		opts.ConcordExe = resolveOptionPath(currentDir, value, "concord.exe")
	}

	if value, found := iniGet(lines, optionsSection, "sing-box-config-file"); found {
		if !isRootedPath(value) {
			base := value
			coreDir := includeTrailingPathDelimiter(filepath.Dir(opts.SBExe))
			for _, candidate := range []string{currentDir + base, coreDir + base} {
				if fileExists(candidate) {
					value = candidate
					break
				}
			}
		}
		opts.SBConfigFile = value
	}
	if value, found := iniGet(lines, optionsSection, "mihomo-config-file"); found {
		opts.MihomoConfigFile = resolveOptionPath(currentDir, value, "config.yaml")
	}
	if value, found := iniGet(lines, optionsSection, "xray-config-file"); found {
		opts.XrayConfigFile = resolveOptionPath(currentDir, value, "xray.json")
	}
	if value, found := iniGet(lines, optionsSection, "concord-config-file"); found {
		opts.ConcordConfigFile = resolveOptionPath(currentDir, value, "config.yaml")
	}

	if value, found := iniGet(lines, optionsSection, "tun-start-mode"); found {
		opts.TunStartMode = parseTunStartMode(value)
	}
	if value, found := iniGet(lines, optionsSection, "system-proxy-auto"); found {
		opts.SystemProxyAuto = parseBool(value, false)
	}
	if value, found := iniGet(lines, optionsSection, "selector-menu-layout"); found {
		opts.SelectorMenuLayout = parseSelectorMenuLayout(value)
	}
	if value, found := iniGet(lines, optionsSection, "log-file"); found {
		if value != "" && !isRootedPath(value) {
			value = currentDir + value
		}
		opts.LogFile = value
	}

	return opts
}

func resolveCoreExe(value, baseDir, fallbackName string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return baseDir + fallbackName
	}
	if isRootedPath(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(baseDir, value)
}

func resolveOptionPath(baseDir, value, fallback string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		value = fallback
	}
	if isRootedPath(value) {
		return filepath.Clean(value)
	}
	return filepath.Join(baseDir, value)
}

func saveOptions(filename string, core coreKind, paths corePaths, layout selectorMenuLayout) error {
	return updateOptionsFile(filename, func(lines []string) []string {
		lines = iniSet(lines, optionsSection, "core", coreKindToValue(core))
		lines = iniSet(lines, optionsSection, "sing-box-exe", paths.SBExe)
		lines = iniSet(lines, optionsSection, "sing-box-config-file", paths.SBConfigFile)
		lines = iniSet(lines, optionsSection, "mihomo-exe", paths.MihomoExe)
		lines = iniSet(lines, optionsSection, "mihomo-config-file", paths.MihomoConfigFile)
		lines = iniSet(lines, optionsSection, "xray-exe", paths.XrayExe)
		lines = iniSet(lines, optionsSection, "xray-config-file", paths.XrayConfigFile)
		lines = iniSet(lines, optionsSection, "concord-exe", paths.ConcordExe)
		lines = iniSet(lines, optionsSection, "concord-config-file", paths.ConcordConfigFile)
		return iniSet(lines, optionsSection, "selector-menu-layout", layoutToValue(layout))
	})
}

func saveTunState(filename string, enabled bool) error {
	value := "off"
	if enabled {
		value = "on"
	}
	return updateOptionsFile(filename, func(lines []string) []string {
		return iniSet(lines, optionsSection, "tun-start-mode", value)
	})
}

func saveSystemProxyState(filename string, enabled bool) error {
	value := "0"
	if enabled {
		value = "1"
	}
	return updateOptionsFile(filename, func(lines []string) []string {
		return iniSet(lines, optionsSection, "system-proxy-auto", value)
	})
}

func updateOptionsFile(filename string, update func([]string) []string) error {
	lines, hadBOM, _ := readTextLines(filename)
	if lines == nil {
		lines = []string{}
	}
	lines = update(lines)

	text := strings.Join(lines, "\r\n")
	if !strings.HasSuffix(text, "\r\n") {
		text += "\r\n"
	}
	if hadBOM {
		text = "\uFEFF" + text
	}
	return writeFileAtomically(filename, []byte(text))
}

// writeFileAtomically renames over the target so a crash mid-write cannot
// leave a truncated options file behind.
func writeFileAtomically(filename string, data []byte) error {
	tmp := filename + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, filename); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func parseTunStartMode(value string) tunStartMode {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "off", "0":
		return tsmOff
	default:
		return tsmOn
	}
}

func parseSelectorMenuLayout(value string) selectorMenuLayout {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "flat":
		return smlFlat
	case "nested":
		return smlNested
	default:
		return smlAuto
	}
}

func layoutToValue(layout selectorMenuLayout) string {
	switch layout {
	case smlFlat:
		return "flat"
	case smlNested:
		return "nested"
	default:
		return "auto"
	}
}

func parseBool(value string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return def
	}
}

func includeTrailingPathDelimiter(path string) string {
	if path == "" {
		return string(os.PathSeparator)
	}
	last := path[len(path)-1]
	if last != '\\' && last != '/' {
		return path + string(os.PathSeparator)
	}
	return path
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// --- INI helpers ---------------------------------------------------------

func readTextLines(filename string) ([]string, bool, bool) {
	data, err := os.ReadFile(filename)
	if err != nil {
		return nil, false, false
	}
	text, hadBOM := decodeTextBytes(data)
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = strings.TrimSuffix(text, "\n")
	if text == "" {
		return []string{}, hadBOM, true
	}
	return strings.Split(text, "\n"), hadBOM, true
}

func iniGet(lines []string, section, key string) (string, bool) {
	inSection := false
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			inSection = strings.EqualFold(name, section)
			continue
		}
		if !inSection {
			continue
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq < 0 {
			continue
		}
		name := strings.TrimSpace(trimmed[:eq])
		if !strings.EqualFold(name, key) {
			continue
		}
		value := strings.TrimSpace(trimmed[eq+1:])
		if len(value) >= 2 {
			if (value[0] == '"' && value[len(value)-1] == '"') || (value[0] == '\'' && value[len(value)-1] == '\'') {
				value = strings.TrimSpace(value[1 : len(value)-1])
			}
		}
		return value, true
	}
	return "", false
}

func iniSet(lines []string, section, key, value string) []string {
	sectionStart := -1
	sectionEnd := len(lines)
	inSection := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			name := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			if inSection {
				sectionEnd = i
				break
			}
			if strings.EqualFold(name, section) {
				sectionStart = i
				inSection = true
			}
		}
	}

	newLine := key + "=" + strings.ReplaceAll(strings.ReplaceAll(value, "\r", " "), "\n", " ")

	if sectionStart < 0 {
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) != "" {
			lines = append(lines, "")
		}
		lines = append(lines, "["+section+"]", newLine)
		return lines
	}

	for i := sectionStart + 1; i < sectionEnd; i++ {
		trimmed := strings.TrimSpace(lines[i])
		if trimmed == "" || strings.HasPrefix(trimmed, ";") || strings.HasPrefix(trimmed, "#") {
			continue
		}
		eq := strings.IndexByte(trimmed, '=')
		if eq < 0 {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(trimmed[:eq]), key) {
			lines[i] = newLine
			return lines
		}
	}

	insertAt := sectionEnd
	for insertAt > sectionStart+1 && strings.TrimSpace(lines[insertAt-1]) == "" {
		insertAt--
	}
	lines = append(lines, "")
	copy(lines[insertAt+1:], lines[insertAt:])
	lines[insertAt] = newLine
	return lines
}
