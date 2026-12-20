package fileidentity

import "testing"

func TestFileURI(t *testing.T) {
	for _, tc := range []struct {
		name    string
		windows bool
		want    string
	}{
		{`D:\work\100% #1\db.sqlite`, true, "file:///D:/work/100%25%20%231/db.sqlite"},
		{`c:/用户/index.db`, true, "file:///c:/%E7%94%A8%E6%88%B7/index.db"},
		{`\\server\share\my db`, true, "file:////server/share/my%20db"},
		{`/tmp/a\b?x.db`, false, "file:///tmp/a%5Cb%3Fx.db"},
	} {
		if got := fileURI(tc.name, "mode=ro", tc.windows); got != tc.want+"?mode=ro" {
			t.Errorf("fileURI(%q) = %q, want %q", tc.name, got, tc.want+"?mode=ro")
		}
	}
}
