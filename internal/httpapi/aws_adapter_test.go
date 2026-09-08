package httpapi

import "testing"

func TestFunctionARNFromURI(t *testing.T) {
	for _, test := range []struct {
		uri, want string
	}{
		{"arn:aws:apigateway:us-east-1:lambda:path/2015-03-31/functions/arn:aws:lambda:us-east-1:123:function:handler:live/invocations", "arn:aws:lambda:us-east-1:123:function:handler:live"},
		{"invalid", ""},
	} {
		if got := functionARNFromURI(test.uri); got != test.want {
			t.Fatalf("functionARNFromURI(%q) = %q, want %q", test.uri, got, test.want)
		}
	}
}
