package main

import (
	"testing"

	publicmanifest "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

// The embedded manifest must load with the SDK. Silo pins the "lidarr"
// capability to music requests by its id, so the id must not change.
func TestManifestLoads(t *testing.T) {
	m, err := publicmanifest.Load(manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	if id := m.GetCapabilities()[0].GetId(); id != "lidarr" {
		t.Fatalf("capability id = %q", id)
	}
}
