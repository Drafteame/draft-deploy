package baseline

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// Tiny stand-ins for the testify calls, because the module does not depend on
// testify. assert reports and continues; require stops the test.
type checker struct{ fatal bool }

var (
	assert  = checker{}
	require = checker{fatal: true}
)

func (c checker) fail(t testing.TB, format string, args ...any) {
	t.Helper()
	if c.fatal {
		t.Fatalf(format, args...)
	}
	t.Errorf(format, args...)
}

func (c checker) Equal(t testing.TB, want, got any, msg ...any) {
	t.Helper()
	if !reflect.DeepEqual(want, got) {
		c.fail(t, "not equal %v\nwant: %#v\ngot:  %#v", msg, want, got)
	}
}

func (c checker) EqualValues(t testing.TB, want, got any) {
	t.Helper()
	if fmt.Sprint(want) != fmt.Sprint(got) {
		c.fail(t, "not equal\nwant: %v\ngot:  %v", want, got)
	}
}

func (c checker) NoError(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		c.fail(t, "unexpected error: %v", err)
	}
}

func (c checker) Error(t testing.TB, err error) {
	t.Helper()
	if err == nil {
		c.fail(t, "expected an error")
	}
}

func (c checker) ErrorIs(t testing.TB, err, target error) {
	t.Helper()
	if !errors.Is(err, target) {
		c.fail(t, "error %v is not %v", err, target)
	}
}

func (c checker) NotErrorIs(t testing.TB, err, target error) {
	t.Helper()
	if errors.Is(err, target) {
		c.fail(t, "error %v must not be %v", err, target)
	}
}

func (c checker) Contains(t testing.TB, s, sub string) {
	t.Helper()
	if !strings.Contains(s, sub) {
		c.fail(t, "%q does not contain %q", s, sub)
	}
}

func (c checker) NotContains(t testing.TB, s, sub string) {
	t.Helper()
	if strings.Contains(s, sub) {
		c.fail(t, "%q must not contain %q", s, sub)
	}
}

func (c checker) Len(t testing.TB, v any, n int, _ ...any) {
	t.Helper()
	if l := reflect.ValueOf(v).Len(); l != n {
		c.fail(t, "len %d, want %d", l, n)
	}
}

func (c checker) True(t testing.TB, ok bool, msg ...any) {
	t.Helper()
	if !ok {
		c.fail(t, "expected true %v", msg)
	}
}

func (c checker) NotEmpty(t testing.TB, s string) {
	t.Helper()
	if s == "" {
		c.fail(t, "expected non-empty")
	}
}

func (c checker) Nil(t testing.TB, v any) {
	t.Helper()
	if v != nil && !reflect.ValueOf(v).IsNil() {
		c.fail(t, "expected nil, got %v", v)
	}
}

func (c checker) NotNil(t testing.TB, v any) {
	t.Helper()
	if v == nil || reflect.ValueOf(v).IsNil() {
		c.fail(t, "expected non-nil")
	}
}
