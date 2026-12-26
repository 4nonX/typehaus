package agent

import (
	"fmt"
	"os"
	"testing"

	"golang.org/x/sys/windows/registry"
)

// The registry value of an adopted font is found by the hash in its name.
// Uses a throwaway key, not the real font list.
func TestAdoptRegistration(t *testing.T) {
	path := fmt.Sprintf(`Software\typehaus-test-%d`, os.Getpid())
	k, _, err := registry.CreateKey(registry.CURRENT_USER, path, registry.SET_VALUE)
	if err != nil {
		t.Fatal(err)
	}
	defer registry.DeleteKey(registry.CURRENT_USER, path)
	defer k.Close()
	for _, n := range []string{"Demo Bold", "Demo Bold [typehaus 11111111]", "Demo Bold [typehaus 0123abcd]"} {
		if err := k.SetStringValue(n, `C:\x.ttf`); err != nil {
			t.Fatal(err)
		}
	}
	f := &Installed{SHA256: "0123abcdef", FullName: "from file"}
	adoptRegistration(f, registry.CURRENT_USER, path)
	if f.RegName != "Demo Bold [typehaus 0123abcd]" || f.FullName != "Demo Bold" {
		t.Fatalf("%+v", f)
	}
	f = &Installed{SHA256: "9999999999", FullName: "from file"}
	adoptRegistration(f, registry.CURRENT_USER, path)
	if f.RegName != "" || f.FullName != "from file" {
		t.Fatalf("%+v", f)
	}
}
