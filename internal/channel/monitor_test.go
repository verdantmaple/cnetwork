package channel

import (
	"cnetwork/internal/config"
	"os"
	"path/filepath"
	"testing"
)

func TestMonitorSwitchPersistsAndSurvivesEdits(t *testing.T) {
	cc := config.Channel{ID: "phone", Bind: config.Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 29991}
	path := filepath.Join(t.TempDir(), "config.yaml")
	m := New(config.Config{Channels: []config.Channel{cc}}, nil, path)
	if err := m.SetConnectionDetails("phone", false); err != nil {
		t.Fatal(err)
	}
	loaded, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	restored := New(loaded, nil, path)
	_, states := restored.Monitor(map[string]bool{"phone": true})
	if states[0].Monitor.DetailsEnabled {
		t.Fatal("restart lost preference")
	}
	if err := restored.UpdateChannel("phone", cc, false); err != nil {
		t.Fatal(err)
	}
	if !restored.Config().Channels[0].DisableConnectionDetails {
		t.Fatal("ordinary edit reset switch")
	}
	if err := restored.SetConnectionDetails("phone", true); err != nil {
		t.Fatal(err)
	}
	loaded, err = config.Load(path)
	if err != nil || loaded.Channels[0].DisableConnectionDetails {
		t.Fatal("enable did not persist")
	}
}
func TestMonitorSwitchSaveFailureKeepsState(t *testing.T) {
	dir := t.TempDir()
	block := filepath.Join(dir, "block")
	os.WriteFile(block, []byte("x"), 0600)
	cc := config.Channel{ID: "phone", Bind: config.Match{Ifname: "usb"}, Listen: "127.0.0.1", Port: 29991}
	m := New(config.Config{Channels: []config.Channel{cc}}, nil, filepath.Join(block, "config.yaml"))
	if err := m.SetConnectionDetails("phone", false); err == nil {
		t.Fatal("expected write failure")
	}
	_, states := m.Monitor(nil)
	if !states[0].Monitor.DetailsEnabled || m.Config().Channels[0].DisableConnectionDetails {
		t.Fatal("failed save changed state")
	}
}
