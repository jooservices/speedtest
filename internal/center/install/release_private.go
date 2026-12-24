//go:build !speedtest_public

package install

func loadPublicArtifacts(string) (map[string][]byte, error) { return nil, nil }
