package main

import (
	"errors"
	"path/filepath"
	"strconv"
	"strings"
)

type easyNVRConfigChange struct {
	section string
	key     string
	value   string
}

// Retain the vendor's generated settings, license, and database during restarts.
func configureManagedEasyNVR(dir, prefix string) error {
	for name, changes := range map[string][]easyNVRConfigChange{
		"config.toml": {
			{"Server", "PublicPrefix", strconv.Quote(prefix)},
			{"Server", "AutoRecord", "false"},
		},
		"sms.toml": {
			{"hlsConfig", "enable", "true"},
			{"recordConfig", "enableFlv", "false"},
			{"recordConfig", "enableMpegts", "false"},
			{"recordConfig", "enableFmp4", "false"},
		},
	} {
		path := filepath.Join(dir, "configs", name)
		source, err := readPrivateDocument(path)
		if err != nil {
			return err
		}
		current := string(source)
		for _, change := range changes {
			current, err = updateEasyNVRTOML(current, change)
			if err != nil {
				return err
			}
		}
		if current != string(source) {
			if err := writePrivateBytes(path, []byte(current), false); err != nil {
				return err
			}
		}
	}
	return nil
}

func updateEasyNVRTOML(data string, change easyNVRConfigChange) (string, error) {
	lines := strings.Split(data, "\n")
	section := ""
	match := -1
	for index, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			continue
		}
		if section != change.section || strings.HasPrefix(line, "#") {
			continue
		}
		key, _, found := strings.Cut(line, "=")
		if found && strings.TrimSpace(key) == change.key {
			if match != -1 {
				return "", errors.New("接入服务配置含重复设置")
			}
			match = index
		}
	}
	if match == -1 {
		return "", errors.New("接入服务生成的配置格式不受支持")
	}
	lines[match] = change.key + " = " + change.value
	return strings.Join(lines, "\n"), nil
}
