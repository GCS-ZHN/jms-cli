package buildinfo

import "testing"

func TestEqualRequiresVersionRevisionAndIdentity(t *testing.T) {
	base := Info{Version: "1.1.0", Revision: "abc"}
	if !base.Equal(base) {
		t.Fatal("identical builds should match")
	}
	if base.Equal(Info{Version: "1.1.0", Revision: "def"}) {
		t.Fatal("different revisions should not match")
	}
	if base.Equal(Info{Version: "1.2.0", Revision: "abc"}) {
		t.Fatal("different versions should not match")
	}
	dev := Info{Version: "dev"}
	if dev.Validate() == nil || dev.Equal(dev) {
		t.Fatal("bare dev build must not establish identity")
	}
}
