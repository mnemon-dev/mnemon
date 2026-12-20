package sessioninput

import (
	"database/sql"
	"path/filepath"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func TestAntigravityStructuredMessageTime(t *testing.T) {
	bytesField := func(n protowire.Number, data []byte) []byte {
		return protowire.AppendBytes(protowire.AppendTag(nil, n, protowire.BytesType), data)
	}
	created := bytesField(1, []byte{8, 128, 226, 207, 170, 6, 16, 192, 196, 7}) // 1700000000s, 123456ns
	other := bytesField(1, []byte{8, 1})
	private := bytesField(8, []byte{8, 2})
	payload := bytesField(5, created)
	bad := []byte{8, 1, 16, 128, 148, 235, 220, 3} // 1e9 nanoseconds
	for _, tc := range []struct {
		name          string
		meta, payload []byte
		want          string
	}{
		{"identical", created, payload, "2023-11-14T22:13:20.000123456Z"},
		{"payload-only", nil, payload, "2023-11-14T22:13:20.000123456Z"},
		{"metadata-only", created, nil, "2023-11-14T22:13:20.000123456Z"},
		{"conflict", other, payload, ""},
		{"no creation time", private, nil, ""},
		{"missing seconds", bytesField(1, []byte{16, 1}), nil, ""},
		{"zero", bytesField(1, []byte{8, 0}), nil, ""},
		{"truncated", bytesField(1, []byte{8, 128}), nil, ""},
		{"duplicate", bytesField(1, []byte{8, 1, 8, 2}), nil, ""},
		{"nanoseconds out of range", bytesField(1, bad), nil, ""},
	} {
		if got := antigravityCreatedAt(tc.meta, tc.payload); got != tc.want {
			t.Errorf("%s got %q want %q", tc.name, got, tc.want)
		}
	}
	path := filepath.Join(t.TempDir(), "conversation.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	user := append(bytesField(19, bytesField(3, bytesField(1, []byte("2026/01/01?")))), payload...)
	assistant := bytesField(20, bytesField(1, []byte("reply")))
	if _, err := db.Exec("CREATE TABLE steps(idx,step_type,step_payload,metadata); INSERT INTO steps VALUES(42,14,?,?),(43,15,?,?)", user, created, assistant, private); err != nil {
		t.Fatal(err)
	}
	db.Close()
	got := checkRead(t, "antigravity", path)
	if dialogue(got) != "user: 2026/01/01?\nassistant: reply" || got.Sessions[0].Records[0].EventAt != "2023-11-14T22:13:20.000123456Z" || got.Sessions[0].Records[1].EventAt != "" {
		t.Fatalf("unexpected records %+v", got.Sessions[0].Records)
	}
}
