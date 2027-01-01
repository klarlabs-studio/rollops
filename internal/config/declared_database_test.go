package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDeclaredDatabaseFields(t *testing.T) {
	for _, tt := range []struct {
		name, database string
		valid          bool
	}{
		{name: "one forward and one reverse", database: `{"forward":{"command":"backup","timeout":"30m"},"reverse":{"command":"restore"},"when":"pre-deploy","backwardCompatible":false}`, valid: true},
		{name: "invalid name", database: `{"forward":{"command":"backup now"},"when":"pre-deploy"}`},
		{name: "over maximum timeout", database: `{"forward":{"command":"backup","timeout":"31m"},"when":"pre-deploy"}`},
		{name: "invalid timeout", database: `{"forward":{"command":"backup","timeout":"long"},"when":"pre-deploy"}`},
		{name: "timing without forward", database: `{"when":"pre-deploy"}`},
		{name: "invalid timing", database: `{"forward":{"command":"backup"},"when":"before"}`},
		{name: "argv", database: `{"forward":{"command":"backup","argv":["backup"]},"when":"pre-deploy"}`},
		{name: "shell", database: `{"forward":{"command":"backup"},"when":"pre-deploy","shell":"backup"}`},
		{name: "image", database: `{"forward":{"command":"backup","image":"registry.example.test/backup"},"when":"pre-deploy"}`},
		{name: "hook list", database: `{"forward":[{"command":"backup"}],"when":"pre-deploy"}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := validDeclaredRelease()
			raw, err := json.Marshal(d)
			if err != nil {
				t.Fatal(err)
			}
			dec := json.NewDecoder(strings.NewReader(strings.TrimSuffix(string(raw), "}") + `,"database":` + tt.database + "}"))
			dec.DisallowUnknownFields()
			err = dec.Decode(&d)
			if err == nil {
				err = d.Validate()
			}
			if (err == nil) != tt.valid {
				t.Fatalf("declared database %s: %v, want valid=%v", tt.database, err, tt.valid)
			}
		})
	}
}
