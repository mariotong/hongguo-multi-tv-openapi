package sign

import "testing"

func TestUADigestFollowsUserAgentChange(t *testing.T) {
	s := New("UA-one")
	s.fields("q", "", 1_800_000_000_000)
	s.UserAgent = "UA-two"
	got := s.fields("q", "", 1_800_000_000_000)
	want := New("UA-two").fields("q", "", 1_800_000_000_000)
	if *got != *want {
		t.Fatal("fields kept the digest of the old user agent")
	}
}
