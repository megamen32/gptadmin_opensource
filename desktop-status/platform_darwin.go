package main

import (
	"bytes"
	"encoding/xml"
	"os"
	"path/filepath"
)

func fallback(string, string) bool { return false }
func autostart(_ string, exe string, on bool) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	file := filepath.Join(home, "Library", "LaunchAgents", "com.gptadmin.status.plist")
	if !on {
		err = os.Remove(file)
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err = os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	var escaped bytes.Buffer
	if err = xml.EscapeText(&escaped, []byte(exe)); err != nil {
		return err
	}
	return os.WriteFile(file, []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>Label</key><string>com.gptadmin.status</string>
<key>ProgramArguments</key><array><string>`+escaped.String()+`</string><string>run</string></array>
<key>RunAtLoad</key><true/><key>LimitLoadToSessionType</key><string>Aqua</string></dict></plist>`), 0600)
}
