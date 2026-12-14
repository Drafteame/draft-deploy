package fault

import "testing"

func TestCutIsNoopByDefault(t *testing.T) {
	t.Parallel()
	for _, p := range Phases {
		if err := Cut("2", p); err != nil {
			t.Fatalf("Cut(%s) = %v, want nil in a production build", p, err)
		}
	}
}
