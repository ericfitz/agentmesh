//go:build !windows

package sessionstate

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// A write that cannot create its temporary file (the directory refuses it)
// leaves the earlier file whole.
func TestCrashLeavesPreviousFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory modes")
	}
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	want := sampleDelivery()
	setDelivery(t, dir, "s1", want)
	p := filepath.Join(Dir(dir), "s1.json")
	before, _ := os.ReadFile(p)
	if err := os.Chmod(Dir(dir), 0o500); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(Dir(dir), 0o700) }()
	_, err := UpdateDelivery(dir, "s1", func(_ File, d *Delivery) error { d.Known = append(d.Known, 77); return nil })
	if err == nil {
		t.Fatal("update into a read-only directory succeeded")
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Fatal("the failed write damaged the file")
	}
	got, err := Read(dir, "s1")
	if err != nil || !reflect.DeepEqual(got.Delivery, want) {
		t.Fatalf("%+v, %v", got, err)
	}
}

// A read error other than not-exist (here: permission denied) makes Write
// fail rather than replace the file with an empty Delivery.
func TestWriteRefusesOnReadError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	dir := t.TempDir()
	if err := Write(dir, sample("s1")); err != nil {
		t.Fatal(err)
	}
	setDelivery(t, dir, "s1", sampleDelivery())
	p := filepath.Join(Dir(dir), "s1.json")
	before, _ := os.ReadFile(p)
	if err := os.Chmod(p, 0); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, sample("s1")); err == nil {
		t.Fatal("Write succeeded over an unreadable file")
	}
	if err := os.Chmod(p, 0o600); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(p)
	if !bytes.Equal(before, after) {
		t.Fatal("the unreadable file was replaced")
	}
}
