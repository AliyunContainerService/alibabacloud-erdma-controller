package deviceplugin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/types"
)

func TestDockerPodConfig(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/_ping":
			w.Header().Set("API-Version", "1.41")
		case "/v1.41/containers/json":
			assert.JSONEq(t, `{"label":{
				"io.kubernetes.docker.type=podsandbox":true,
				"io.kubernetes.pod.namespace=default":true,
				"io.kubernetes.pod.name=worker":true
			}}`, r.URL.Query().Get("filters"))
			_, _ = fmt.Fprint(w, `[{"Id":"sandbox"}]`)
		case "/v1.41/containers/sandbox/json":
			_, _ = fmt.Fprint(w, `{"State":{"Pid":123},"Config":{"Labels":{
				"annotation.network.alibabacloud.com/erdma-smcr":"true"
			}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	c, err := client.New(client.WithHost("tcp://" + strings.TrimPrefix(server.URL, "http://")))
	require.NoError(t, err)
	previous := dockerClient
	dockerClient = c
	defer func() {
		dockerClient = previous
		assert.NoError(t, c.Close())
	}()

	got, err := getPodConfig(types.NamespacedName{Namespace: "default", Name: "worker"})
	require.NoError(t, err)
	assert.Equal(t, &podConfig{Netns: "/proc/123/ns/net", SMCR: true}, got)
}
