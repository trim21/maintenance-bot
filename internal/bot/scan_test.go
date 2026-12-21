package bot

import (
	"reflect"
	"testing"
)

func TestBuildScanOrder(t *testing.T) {
	numbers := []int{1, 2, 3, 5}
	if got := buildScanOrder(numbers, 0); !reflect.DeepEqual(got, []int{1, 2, 3, 5}) {
		t.Fatalf("repo-wide order = %v", got)
	}
	if got := buildScanOrder(numbers, 3); !reflect.DeepEqual(got, []int{3, 1, 2, 5}) {
		t.Fatalf("focused open PR order = %v", got)
	}
	if got := buildScanOrder(numbers, 9); !reflect.DeepEqual(got, []int{9, 1, 2, 3, 5}) {
		t.Fatalf("focused closed/unknown PR order = %v", got)
	}
}
