//
// Licensed to the Apache Software Foundation (ASF) under one
// or more contributor license agreements.  See the NOTICE file
// distributed with this work for additional information
// regarding copyright ownership.  The ASF licenses this file
// to you under the Apache License, Version 2.0 (the
// "License"); you may not use this file except in compliance
// with the License.  You may obtain a copy of the License at
//
//   http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing,
// software distributed under the License is distributed on an
// "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY
// KIND, either express or implied.  See the License for the
// specific language governing permissions and limitations
// under the License.
//

package mount

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

const (
	volA = "020ac19d-748f-4532-b15e-193cdb8788e0" // serial 020ac19d748f4532b15e
	volB = "0b482b64-927a-4144-8094-2bf7b6605e92" // serial 0b482b64927a41448094
	root = "72480e7a-0ea4-4a9b-854f-000000000000" // serial 72480e7a0ea44a9b854f
)

// byID creates a fake /dev/disk/by-id with links name -> dev/target.
func byID(t *testing.T, links map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	byIDDir := filepath.Join(dir, "by-id")
	if err := os.MkdirAll(filepath.Join(dir, "dev"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(byIDDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, target := range links {
		dev := filepath.Join(dir, "dev", target)
		if err := os.WriteFile(dev, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(dev, filepath.Join(byIDDir, name)); err != nil {
			t.Fatal(err)
		}
	}

	return byIDDir
}

func TestSerialDevice(t *testing.T) {
	for _, prefix := range []string{"virtio-", "scsi-0QEMU_QEMU_HARDDISK_", "ata-QEMU_HARDDISK_", "scsi-"} {
		dir := byID(t, map[string]string{prefix + diskUUIDToSerial(volA): "sdc"})
		got, err := serialDevice(dir, volA)
		if err != nil || got != filepath.Join(dir, prefix+diskUUIDToSerial(volA)) {
			t.Errorf("%s: got %q, %v", prefix, got, err)
		}
	}
}

// The lab case: KVM with virtio-scsi, volume A's disk not visible yet, volume B
// attached as /dev/sdb. A has no serial link, and the node is recognized as KVM,
// so getDevicePathBySerialID returns "" instead of scanning /dev/sdX.
func TestSerialDeviceMissingOnKVM(t *testing.T) {
	dir := byID(t, map[string]string{
		"scsi-0QEMU_QEMU_HARDDISK_" + diskUUIDToSerial(root): "sda",
		"scsi-0QEMU_QEMU_HARDDISK_" + diskUUIDToSerial(volB): "sdb",
		"ata-QEMU_DVD-ROM_QM00003":                           "sr0",
	})
	got, err := serialDevice(dir, volA)
	if err != nil || got != "" {
		t.Fatalf("serialDevice(volA) = %q, %v; want none", got, err)
	}
	kvm, err := isKVM(t.TempDir(), dir)
	if err != nil || !kvm {
		t.Fatalf("isKVM = %v, %v; want true", kvm, err)
	}
}

func TestIsKVM(t *testing.T) {
	cases := []struct {
		dmi   map[string]string
		links map[string]string
		want  bool
	}{
		{nil, map[string]string{"virtio-" + diskUUIDToSerial(root): "vda"}, true},
		{nil, map[string]string{"scsi-0QEMU_QEMU_HARDDISK_" + diskUUIDToSerial(root): "sda"}, true},
		{nil, map[string]string{"ata-QEMU_HARDDISK_" + diskUUIDToSerial(root): "sda"}, true},
		{nil, map[string]string{"ata-QEMU_DVD-ROM_QM00003": "sr0"}, false}, // CD-ROM only
		{nil, map[string]string{"wwn-0x6000c29a1b2c3d4e": "sda"}, false},   // VMware
		// XenServer HVM guest with QEMU-emulated IDE disks: QEMU's default serial, not CloudStack's.
		{map[string]string{"sys_vendor": "Xen\n"}, map[string]string{"ata-QEMU_HARDDISK_QM00001": "sda"}, false},
		{nil, map[string]string{"virtio-" + diskUUIDToSerial(root) + "-part1": "vda1"}, false}, // a partition link alone
		{nil, map[string]string{}, false},
		// From SMBIOS, before any disk link exists.
		{map[string]string{"product_name": "CloudStack KVM Hypervisor\n", "sys_vendor": "Apache Software Foundation\n"}, nil, true},
		{map[string]string{"chassis_vendor": "QEMU\n"}, nil, true},
		{map[string]string{"sys_vendor": "VMware, Inc.\n", "product_name": "VMware Virtual Platform\n"}, nil, false},
		{map[string]string{"sys_vendor": "Xen\n", "product_name": "HVM domU\n"}, nil, false},
	}
	for i, c := range cases {
		dmi := t.TempDir()
		for f, v := range c.dmi {
			if err := os.WriteFile(filepath.Join(dmi, f), []byte(v), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		got, err := isKVM(dmi, byID(t, c.links))
		if err != nil || got != c.want {
			t.Errorf("case %d: isKVM = %v, %v; want %v", i, got, err, c.want)
		}
	}
	if got, err := isKVM(t.TempDir(), filepath.Join(t.TempDir(), "missing")); err != nil || got {
		t.Errorf("missing by-id dir: isKVM = %v, %v; want false, nil", got, err)
	}
}

const scannedDisk = "/dev/sdb"

// The rule of issue #49: on KVM the disk is found by its serial or not at all,
// never by scanning for an unmounted /dev/sdX (that may be another volume).
// Without serials (XenServer, VMware) the scan is kept.
func TestLookupDeviceNeverScansOnKVM(t *testing.T) {
	scanned := 0
	scan := func(context.Context, string) string {
		scanned++

		return scannedDisk
	}
	kvmDMI := t.TempDir()
	if err := os.WriteFile(filepath.Join(kvmDMI, "product_name"), []byte("CloudStack KVM Hypervisor\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	vmwareDMI := t.TempDir()
	if err := os.WriteFile(filepath.Join(vmwareDMI, "sys_vendor"), []byte("VMware, Inc.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherOnly := map[string]string{"scsi-0QEMU_QEMU_HARDDISK_" + diskUUIDToSerial(volB): "sdb"}
	withA := map[string]string{
		"scsi-0QEMU_QEMU_HARDDISK_" + diskUUIDToSerial(volB): "sdb",
		"scsi-0QEMU_QEMU_HARDDISK_" + diskUUIDToSerial(volA): "sdc",
	}

	// KVM, volume A's link not there yet, volume B attached: wait, don't scan.
	got, err := lookupDevice(context.Background(), byID(t, otherOnly), kvmDMI, volA, scan)
	if err != nil || got != "" || scanned != 0 {
		t.Errorf("KVM without A's serial: got %q, %v, scanned %d times; want \"\", nil, 0", got, err, scanned)
	}
	// KVM before any disk link exists (SMBIOS only): still no scan.
	got, err = lookupDevice(context.Background(), byID(t, nil), kvmDMI, volA, scan)
	if err != nil || got != "" || scanned != 0 {
		t.Errorf("KVM without links: got %q, %v, scanned %d times; want \"\", nil, 0", got, err, scanned)
	}
	// KVM with A's link: that disk.
	dir := byID(t, withA)
	got, err = lookupDevice(context.Background(), dir, kvmDMI, volA, scan)
	if err != nil || got != filepath.Join(dir, "scsi-0QEMU_QEMU_HARDDISK_"+diskUUIDToSerial(volA)) || scanned != 0 {
		t.Errorf("KVM with A's serial: got %q, %v, scanned %d times", got, err, scanned)
	}
	// VMware (no serials): the scan as before.
	got, err = lookupDevice(context.Background(), byID(t, nil), vmwareDMI, volA, scan)
	if err != nil || got != scannedDisk || scanned != 1 {
		t.Errorf("VMware: got %q, %v, scanned %d times; want %s from the scan", got, err, scanned, scannedDisk)
	}
}
