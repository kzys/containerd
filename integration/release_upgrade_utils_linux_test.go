/*
   Copyright The containerd Authors.

   Licensed under the Apache License, Version 2.0 (the "License");
   you may not use this file except in compliance with the License.
   You may obtain a copy of the License at

       http://www.apache.org/licenses/LICENSE-2.0

   Unless required by applicable law or agreed to in writing, software
   distributed under the License is distributed on an "AS IS" BASIS,
   WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
   See the License for the specific language governing permissions and
   limitations under the License.
*/

package integration

import (
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/containerd/platforms"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"
	criruntime "k8s.io/cri-api/pkg/apis/runtime/v1"

	containerd "github.com/containerd/containerd/v2/client"
	containerdimages "github.com/containerd/containerd/v2/core/images"
	imagearchive "github.com/containerd/containerd/v2/core/images/archive"
	"github.com/containerd/containerd/v2/integration/chaos/utils"
	"github.com/containerd/containerd/v2/integration/images"
	"github.com/containerd/containerd/v2/integration/remote"
	"github.com/containerd/containerd/v2/pkg/archive"
	"github.com/containerd/containerd/v2/pkg/namespaces"
)

// imagesForUpgradeTest returns the images that TestUpgrade needs.
func imagesForUpgradeTest() []string {
	return []string{
		images.Get(images.BusyBox),
		images.Get(images.Alpine),
		images.Get(images.Pause),
	}
}

// saveImages downloads images and saves them to a tar archive.
func saveImages(ctx context.Context, client *containerd.Client, refs []string, archivePath string) (retErr error) {
	// Don't use CRI's namespace, where the images would be visible to other tests.
	ctx = namespaces.WithNamespace(ctx, "upgrade-test")
	store := client.ImageService()

	// Fetch gets all platforms by default.
	platform := platforms.Default()

	exportOpts := []imagearchive.ExportOpt{imagearchive.WithPlatform(platform)}
	for _, ref := range refs {
		if _, err := client.Fetch(ctx, ref, containerd.WithPlatformMatcher(platform)); err != nil {
			return fmt.Errorf("failed to download image %s: %w", ref, err)
		}
		defer func() {
			err := store.Delete(context.WithoutCancel(ctx), ref, containerdimages.SynchronousDelete())
			retErr = errors.Join(retErr, err)
		}()
		exportOpts = append(exportOpts, imagearchive.WithImage(store, ref))
	}

	f, err := os.Create(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()
	return client.Export(ctx, f, exportOpts...)
}

// importImages imports and unpacks the images in a tar archive
// into the client's default namespace.
func importImages(ctx context.Context, client *containerd.Client, archivePath string) error {
	f, err := os.Open(archivePath)
	if err != nil {
		return err
	}
	defer f.Close()

	imgs, err := client.Import(ctx, f)
	if err != nil {
		return fmt.Errorf("failed to import %s: %w", archivePath, err)
	}
	for _, img := range imgs {
		if err := containerd.NewImage(client, img).Unpack(ctx, ""); err != nil {
			return fmt.Errorf("failed to unpack image %s: %w", img.Name, err)
		}
	}
	return nil
}

// waitForCRIImages waits until CRI lists imported images. Importing them is
// synchronous, but CRI keeps its own list, which it updates from containerd's
// image events.
func waitForCRIImages(ctx context.Context, svc *remote.ImageService, refs []string) error {
	return utils.Retry(ctx, 100*time.Millisecond, 10*time.Second, func(context.Context) error {
		for _, ref := range refs {
			img, err := svc.ImageStatus(&criruntime.ImageSpec{Image: ref})
			if err != nil {
				return err
			}
			if img == nil {
				return fmt.Errorf("image %s is not in CRI", ref)
			}
		}
		return nil
	})
}

// downloadPreviousLatestReleaseBinary downloads the latest version of previous
// release into the target dir.
func downloadPreviousLatestReleaseBinary(t require.TestingT, version, targetDir string) {
	ver := previousReleaseVersion(t, version)

	downloadReleaseBinary(t, targetDir, ver)
}

// downloadReleaseBinary downloads containerd binary with a given release.
//
// NOTE: Use the static build. Release binaries are built on Ubuntu 22.04, so
// the dynamically linked containerd needs GLIBC_2.32 and GLIBC_2.34, which the
// EL8 hosts kept in the VM integration matrix for their old glibc cannot
// provide. The static build has no libc dependency and runs everywhere.
func downloadReleaseBinary(t require.TestingT, targetDir string, ver string) {
	targetURL := fmt.Sprintf("https://github.com/containerd/containerd/releases/download/%s/containerd-static-%s-linux-%s.tar.gz",
		ver, strings.TrimPrefix(ver, "v"), runtime.GOARCH,
	)

	resp, err := http.Get(targetURL) //nolint:gosec
	require.NoError(t, err, "failed to http-get %s", targetURL)

	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	tarReader, err := gzip.NewReader(resp.Body)
	require.NoError(t, err, "%s should be gzip stream", targetURL)

	// NOTE: Use native applier to take release tar.gzip stream as first image layer :)
	_, err = archive.Apply(context.Background(), targetDir, tarReader)
	require.NoError(t, err, "failed to unpack %s gzip stream into %s", targetURL, targetDir)
}

// previousReleaseVersion returns the latest version of previous release.
func previousReleaseVersion(t require.TestingT, version string) string {
	tags := gitLsRemoteCtrdTags(t, fmt.Sprintf("refs/tags/v%s.*", version))
	require.True(t, len(tags) >= 1)

	// sort them and get the latest version
	semver.Sort(tags)
	return tags[len(tags)-1]
}

// gitLsRemoteTags lists containerd tags based on pattern.
func gitLsRemoteCtrdTags(t require.TestingT, pattern string) (_tags []string) {
	cmd := exec.Command("git", "ls-remote", "--tags", "--exit-code",
		"https://github.com/containerd/containerd.git", pattern)

	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "failed to list tags by pattern %s: %s", pattern, string(out))

	// output is like
	//
	// 137288ad010d39ae6ef578fa53bf9b93d1356c3a        refs/tags/v1.6.8
	// 9cd3357b7fd7218e4aec3eae239db1f68a5a6ec6        refs/tags/v1.6.8^{}
	// cec2382030533cf5797d63a4cdb2b255a9c3c7b6        refs/tags/v1.6.9
	// 1c90a442489720eec95342e1789ee8a5e1b9536f        refs/tags/v1.6.9^{}
	refTags := strings.Fields(string(out))
	require.True(t, len(refTags)%2 == 0)

	tags := make([]string, 0, len(refTags)/2)
	for i := 1; i < len(refTags); i += 2 {
		rawTag := refTags[i]
		require.True(t, strings.HasPrefix(rawTag, "refs/tags/"))

		if strings.HasSuffix(rawTag, "^{}") {
			continue
		}
		rawTag = strings.TrimPrefix(rawTag, "refs/tags/")
		tags = append(tags, rawTag)
	}
	return tags
}
