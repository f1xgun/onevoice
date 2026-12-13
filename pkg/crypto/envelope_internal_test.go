package crypto

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecryptFieldsWipesPartialRow(t *testing.T) {
	first, second := []byte("access"), []byte("refresh")
	pts, err := decryptFields([][]byte{first, second, {0}}, func(ct []byte) ([]byte, error) {
		if ct[0] == 0 {
			return nil, ErrInvalidCiphertext
		}
		return ct, nil
	})
	require.ErrorIs(t, err, ErrInvalidCiphertext)
	assert.Nil(t, pts)
	assert.Equal(t, make([]byte, len(first)), first)
	assert.Equal(t, make([]byte, len(second)), second)
}
