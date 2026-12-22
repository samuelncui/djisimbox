package modem

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFactoryModems(t *testing.T) {
	root := t.TempDir()
	for name, id := range map[string][2]string{
		"1-1": {"2ca3", "4006"}, // Factory identity.
		"2-1": {"2c7c", "0125"}, // Converted.
		"3-1": {"2ca3", "0001"}, // Another device of the same vendor.
	} {
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		for file, value := range map[string]string{"idVendor": id[0], "idProduct": id[1]} {
			if err := os.WriteFile(filepath.Join(dir, file), []byte(value+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	// A USB interface directory has no idVendor of its own.
	if err := os.Mkdir(filepath.Join(root, "1-1:1.0"), 0o755); err != nil {
		t.Fatal(err)
	}

	if got := factoryModems(root); got != 1 {
		t.Fatalf("factory modems = %d, want 1", got)
	}
	if got := factoryModems(filepath.Join(root, "absent")); got != 0 {
		t.Fatalf("factory modems without sysfs = %d, want 0", got)
	}
}
