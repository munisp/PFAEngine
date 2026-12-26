package appx

import "testing"

// Wave 28: ReadDSN selection — READ_DATABASE_URL when set, else
// DATABASE_URL, else "". An explicitly EMPTY READ_DATABASE_URL must fall
// back to the primary (same convention as Env).
func TestReadDSN(t *testing.T) {
	cases := []struct {
		name    string
		primary string
		replica string
		want    string
	}{
		{name: "both unset", primary: "", replica: "", want: ""},
		{name: "primary only", primary: "postgres://primary/db", replica: "", want: "postgres://primary/db"},
		{name: "replica set", primary: "postgres://primary/db", replica: "postgres://replica/db", want: "postgres://replica/db"},
		{name: "replica empty falls back", primary: "postgres://primary/db", replica: "", want: "postgres://primary/db"},
		{name: "replica only", primary: "", replica: "postgres://replica/db", want: "postgres://replica/db"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DATABASE_URL", tc.primary)
			t.Setenv("READ_DATABASE_URL", tc.replica)
			if got := ReadDSN(); got != tc.want {
				t.Fatalf("ReadDSN() = %q, want %q", got, tc.want)
			}
		})
	}
}
