package vmhost

import "testing"

// Only layers whose every box has a guest kernel of its own list the vm
// capability: oci's runtime may be gVisor (zm-eakh.12.7.16.9).
func TestVMLayers(t *testing.T) {
	for name := range layers {
		want := name == "tart" || name == "cloudhv" || name == "incus"
		if vmLayers[name] != want {
			t.Errorf("layer %s lists vm: %v, want %v", name, vmLayers[name], want)
		}
	}
	for name := range vmLayers {
		if layers[name] == nil {
			t.Errorf("vm layer %s is no layer", name)
		}
	}
}
