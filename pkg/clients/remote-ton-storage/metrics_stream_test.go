package remotetonstorage

import (
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func TestMeteredStreamResult(t *testing.T) {
	cases := []struct {
		name string
		src  io.Reader
		size uint64
		read int
		want string
	}{
		{name: "read to size", src: strings.NewReader("abcd"), size: 4, read: 4, want: "success"},
		{name: "empty file", src: strings.NewReader(""), size: 0, read: 0, want: "success"},
		{name: "peer lost", src: io.MultiReader(strings.NewReader("ab"), iotest.ErrReader(errors.New("lost peer"))), size: 4, read: 4, want: "error"},
		{name: "reader left", src: strings.NewReader("abcd"), size: 4, read: 2, want: "closed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := &meteredStream{ReadCloser: io.NopCloser(tc.src), size: tc.size}
			_, _ = io.ReadFull(m, make([]byte, tc.read))
			if got := m.result(); got != tc.want {
				t.Fatalf("result %q, want %q", got, tc.want)
			}
		})
	}
}
