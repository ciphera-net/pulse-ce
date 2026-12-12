package ipdata

import "testing"

func TestNewDatacenterDetector_LoadsCIDRs(t *testing.T) {
	d := NewDatacenterDetector()
	if d.Count() < 100 {
		t.Errorf("expected at least 100 CIDRs, got %d", d.Count())
	}
}

func TestIsDatacenter_AWS(t *testing.T) {
	d := NewDatacenterDetector()
	if !d.IsDatacenter("54.192.0.1") {
		t.Error("expected AWS IP 54.192.0.1 to be detected as datacenter")
	}
}

func TestIsDatacenter_GCP(t *testing.T) {
	d := NewDatacenterDetector()
	if !d.IsDatacenter("35.192.0.1") {
		t.Error("expected GCP IP 35.192.0.1 to be detected as datacenter")
	}
}

func TestIsDatacenter_Hetzner(t *testing.T) {
	d := NewDatacenterDetector()
	if !d.IsDatacenter("65.21.1.1") {
		t.Error("expected Hetzner IP 65.21.1.1 to be detected as datacenter")
	}
}

func TestIsDatacenter_Azure(t *testing.T) {
	d := NewDatacenterDetector()
	if !d.IsDatacenter("20.64.0.1") {
		t.Error("expected Azure IP 20.64.0.1 to be detected as datacenter")
	}
	if !d.IsDatacenter("52.160.0.1") {
		t.Error("expected Azure IP 52.160.0.1 to be detected as datacenter")
	}
}

func TestIsDatacenter_Residential(t *testing.T) {
	d := NewDatacenterDetector()
	if d.IsDatacenter("86.92.100.50") {
		t.Error("expected residential IP 86.92.100.50 to NOT be detected as datacenter")
	}
}

func TestIsDatacenter_Localhost(t *testing.T) {
	d := NewDatacenterDetector()
	if d.IsDatacenter("127.0.0.1") {
		t.Error("expected localhost to NOT be detected as datacenter")
	}
}

func TestIsDatacenter_Invalid(t *testing.T) {
	d := NewDatacenterDetector()
	if d.IsDatacenter("not-an-ip") {
		t.Error("expected invalid IP to NOT be detected as datacenter")
	}
}
