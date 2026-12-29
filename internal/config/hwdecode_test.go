package config

import (
	"strings"
	"testing"
)

func TestHWDecodeValidate(t *testing.T) {
	in := []string{"-hwaccel", "qsv"}
	tests := []struct {
		name string
		h    *HWDecode
		want string // part of the error, or "" for none
	}{
		{"unset", nil, ""},
		{"complete", &HWDecode{InputArgs: in, Filter: "vpp_qsv=w={width}:h={height}"}, ""},
		{"no input args", &HWDecode{Filter: "vpp_qsv=w={width}:h={height}"}, "input_args"},
		{"no filter", &HWDecode{InputArgs: in}, "filter"},
		{"filter without a height", &HWDecode{InputArgs: in, Filter: "scale_cuda={width}:-2"}, "{height}"},
	}
	for _, tt := range tests {
		err := tt.h.validate()
		if got := err != nil; got != (tt.want != "") || got && !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: validate() = %v, want error %q", tt.name, err, tt.want)
		}
	}
}
