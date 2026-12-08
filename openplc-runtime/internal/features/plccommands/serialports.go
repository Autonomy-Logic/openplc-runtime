// SPDX-License-Identifier: GPL-3.0-only
// Copyright (c) 2026 Autonomy®

package plccommands

import (
	"bufio"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// serialGlobs are the device patterns of pyserial's list_ports_linux.comports, in its order.
var serialGlobs = []string{"ttyS*", "ttyUSB*", "ttyXRUSB*", "ttyACM*", "ttyAMA*", "rfcomm*", "ttyAP*", "ttyGS*"}

// SerialPorts lists serial ports the way pyserial 3.5 does on Linux.
type SerialPorts struct {
	DevDir string // /dev
	SysDir string // /sys/class/tty
}

// DefaultSerialPorts scans /dev and /sys/class/tty.
func DefaultSerialPorts() SerialPorts {
	return SerialPorts{DevDir: "/dev", SysDir: "/sys/class/tty"}
}

// Port is one entry of the reply.
type Port struct {
	Device      string `json:"device"`
	Description string `json:"description"`
}

// List is handle_list_serial_ports: {"ports": [...]} or {"error": ..., "ports": []}.
func (s SerialPorts) List() map[string]any {
	ports, err := s.Ports()
	if err != nil {
		return map[string]any{"error": err.Error(), "ports": []Port{}}
	}
	return map[string]any{"ports": ports}
}

// Ports is comports() mapped to device and description, without the absent platform ports.
func (s SerialPorts) Ports() ([]Port, error) {
	ports := []Port{}
	for _, pattern := range serialGlobs {
		devices, err := filepath.Glob(filepath.Join(s.DevDir, pattern))
		if err != nil {
			return nil, err
		}
		for _, device := range devices {
			info, err := s.describe(device)
			if err != nil {
				return nil, err
			}
			if info.subsystem == "platform" {
				continue
			}
			description := info.description
			if description == "" {
				description = device
			}
			ports = append(ports, Port{Device: device, Description: description})
		}
	}
	return ports, nil
}

type portInfo struct {
	subsystem   string
	description string
}

func readLine(parts ...string) (string, bool) {
	file, err := os.Open(filepath.Join(parts...))
	if err != nil {
		return "", false
	}
	defer func() { _ = file.Close() }()
	line, err := bufio.NewReader(file).ReadString('\n')
	if err != nil && line == "" {
		return "", true
	}
	return strings.TrimSpace(line), true
}

func realPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	return abs
}

// describe is SysFS.__init__ for the fields the reply uses.
func (s SerialPorts) describe(device string) (portInfo, error) {
	name := filepath.Base(device)
	info := portInfo{description: "n/a"}
	link := filepath.Join(s.SysDir, name, "device")
	if _, err := os.Stat(link); err != nil {
		return info, nil
	}
	devicePath := realPath(link)
	info.subsystem = filepath.Base(realPath(filepath.Join(devicePath, "subsystem")))
	var interfacePath string
	switch info.subsystem {
	case "usb-serial":
		interfacePath = filepath.Dir(devicePath)
	case "usb":
		interfacePath = devicePath
	}
	if interfacePath != "" {
		usbDevicePath := filepath.Dir(interfacePath)
		if _, ok := readLine(usbDevicePath, "bNumInterfaces"); !ok {
			return info, errors.New("int() argument must be a string, a bytes-like object or a real number, not 'NoneType'")
		}
		for _, field := range []string{"idVendor", "idProduct"} {
			raw, ok := readLine(usbDevicePath, field)
			if !ok {
				return info, errors.New("int() can't convert non-string with explicit base")
			}
			if _, err := strconv.ParseInt(strings.TrimSpace(raw), 16, 64); err != nil {
				return info, fmt.Errorf("invalid literal for int() with base 16: %s", pyQuote(raw))
			}
		}
		product, hasProduct := readLine(usbDevicePath, "product")
		iface, hasInterface := readLine(interfacePath, "interface")
		switch {
		case hasInterface:
			productText := "None"
			if hasProduct {
				productText = product
			}
			info.description = productText + " - " + iface
		case hasProduct:
			info.description = product
		default:
			info.description = name
		}
	}
	switch info.subsystem {
	case "pnp", "amba":
		info.description = name
	}
	return info, nil
}
