package server

import (
	"os"
	"reflect"
	"strconv"
	"testing"
)

// /proc agrees with getgroups(2) about this process, which is the one process whose groups the test can
// know without trusting the parser.
func TestGroupsOfSelf(t *testing.T) {
	ids, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	want := make([]string, len(ids))
	for i, id := range ids {
		want[i] = strconv.Itoa(id)
	}
	got, ok := groupsOf(os.Getpid())
	if !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("groupsOf(self) = %q, %v, want %q, true", got, ok, want)
	}
}
