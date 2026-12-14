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
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	diskIDPath = "/dev/disk/by-id"
	dmiIDPath  = "/sys/class/dmi/id"
)

// serialPrefixes are the /dev/disk/by-id name prefixes under which udev
// exposes the serial number of a disk. On KVM, CloudStack sets the serial of
// every volume to diskUUIDToSerial(volume UUID), whatever the disk bus:
//   - virtio-blk:  virtio-<serial>
//   - virtio-scsi: scsi-0QEMU_QEMU_HARDDISK_<serial>
//   - IDE/SATA:    ata-QEMU_HARDDISK_<serial>
//   - other SCSI:  scsi-<serial>
var serialPrefixes = []string{"virtio-", "scsi-0QEMU_QEMU_HARDDISK_", "ata-QEMU_HARDDISK_", "scsi-"}

// cloudStackSerial is the serial CloudStack gives KVM disks: diskUUIDToSerial
// of a volume UUID. QEMU's own default serials (QM00001, used by emulated IDE
// disks also on XenServer HVM guests) do not match it.
var cloudStackSerial = regexp.MustCompile(`^[0-9a-f]{20}$`)

// kvmDiskPrefixes identify a KVM guest by its disks: links with these
// prefixes followed by a CloudStack serial.
var kvmDiskPrefixes = []string{"virtio-", "scsi-0QEMU_QEMU_HARDDISK_", "ata-QEMU_HARDDISK_"}

// CloudStack's KVM agent sets the SMBIOS product of every guest; QEMU sets the
// chassis vendor. Either identifies a KVM guest from boot on, before any disk
// link exists.
const cloudStackKVMProduct = "CloudStack KVM Hypervisor"

// serialDevice returns the by-id path of the disk with the volume's serial, or "".
func serialDevice(byIDDir, volumeID string) (string, error) {
	serial := diskUUIDToSerial(volumeID)
	for _, prefix := range serialPrefixes {
		source := filepath.Join(byIDDir, prefix+serial)
		if _, err := os.Stat(source); err == nil {
			return source, nil
		} else if !os.IsNotExist(err) {
			return "", fmt.Errorf("failed to stat device path %s: %w", source, err)
		}
	}

	return "", nil
}

// isKVM reports whether the node is a KVM guest: from its SMBIOS data, or else
// from a disk with a QEMU serial.
func isKVM(dmiDir, byIDDir string) (bool, error) {
	for file, want := range map[string]string{"product_name": cloudStackKVMProduct, "sys_vendor": "QEMU", "chassis_vendor": "QEMU"} {
		b, err := os.ReadFile(filepath.Join(dmiDir, file))
		if err == nil && strings.TrimSpace(string(b)) == want {
			return true, nil
		}
	}

	entries, err := os.ReadDir(byIDDir)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to read %s: %w", byIDDir, err)
	}
	for _, e := range entries {
		for _, p := range kvmDiskPrefixes {
			if strings.HasPrefix(e.Name(), p) && cloudStackSerial.MatchString(strings.TrimPrefix(e.Name(), p)) {
				return true, nil
			}
		}
	}

	return false, nil
}
