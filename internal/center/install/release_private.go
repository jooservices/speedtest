//go:build !speedtest_public

package install

const installProfile = "private"

func loadPublicArtifacts(string) (map[string][]byte, error) { return nil, nil }
