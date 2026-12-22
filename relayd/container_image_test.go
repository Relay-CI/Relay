package main

import (
	"os"
	"slices"
	"strings"
	"testing"
)

func TestRelayImagesAreNeverPulled(t *testing.T) {
	if !slices.Contains(dockerRunArgs(ContainerSpec{Name: "a", Image: "relay/queue:prod-main-1"}), "--pull=never") {
		t.Fatal("an image built by Relay could be pulled from a registry")
	}
	if slices.Contains(dockerRunArgs(ContainerSpec{Name: "a", Image: "redis:7"}), "--pull=never") {
		t.Fatal("a public image can no longer be pulled")
	}
}

func TestMissingRelayImageAsksForDeploy(t *testing.T) {
	if os.Getenv("RELAY_DOCKER_TESTS") != "1" {
		t.Skip("needs Docker")
	}
	rt := &DockerRuntime{}
	const name = "relay-missing-image-test"
	t.Cleanup(func() { rt.Remove(name) })
	err := rt.RunDetached(ContainerSpec{Name: name, Image: "relay/missing-image-test:none"})
	if err == nil || !strings.Contains(err.Error(), "deploy the lane again") {
		t.Fatalf("got %v", err)
	}
}
