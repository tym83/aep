package policy

import (
	ext "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"testing"
)

func TestBucketParameters(t *testing.T) {
	for _, tt := range []struct {
		users string
		bad   bool
	}{
		{`{"app":{}}`, false}, {`{"app":{"readonly":true}}`, false},
		{`{}`, true}, {`{"a":{},"b":{}}`, true}, {`{"app":{"password":"supplied"}}`, true}, {`{"app":{"readonly":"true"}}`, true},
	} {
		c := Claim()
		c.Spec.Kind = "Bucket"
		c.Spec.EnvironmentParameters = nil
		c.Spec.Parameters = map[string]ext.JSON{"users": {Raw: []byte(tt.users)}}
		_, err := Validate(c, Default(), []string{"Bucket"})
		if (err != nil) != tt.bad {
			t.Fatalf("%s: %v", tt.users, err)
		}
		c.Spec.Parameters["publicRead"] = ext.JSON{Raw: []byte(`true`)}
		if _, err := Validate(c, Default(), []string{"Bucket"}); err == nil {
			t.Fatal("public access accepted")
		}
	}
}
