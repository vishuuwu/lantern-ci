package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSplitYAMLDocuments(t *testing.T) {
	docs := splitYAMLDocuments([]byte("---\na: 1\n--- # sep with comment\nb: 2\r\n---\n\n# only a comment\n"))
	require.Len(t, docs, 2)
	require.Equal(t, "a: 1\n", string(docs[0]))
	require.Equal(t, "b: 2\r\n", string(docs[1]))
}
