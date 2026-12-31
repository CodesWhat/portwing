// SPDX-License-Identifier: MIT

package docker

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// API 1.52 can still include detailed legacy rows in a summary response.
const maxDiskUsageResponse = 4 << 20

// DiskReclaimableBytes contains aggregate byte counts supplied by the daemon.
type DiskReclaimableBytes struct {
	Images     *int64
	Containers *int64
	Volumes    *int64
	BuildCache *int64
}

func (c *Client) DiskReclaimable(ctx context.Context) (DiskReclaimableBytes, error) {
	var result DiskReclaimableBytes
	majorText, minorText, ok := strings.Cut(strings.TrimPrefix(c.apiVersion, "v"), ".")
	major, majorErr := strconv.Atoi(majorText)
	minor, minorErr := strconv.Atoi(minorText)
	if !ok || majorErr != nil || minorErr != nil || major < 1 || (major == 1 && minor < 52) {
		// Older engines lack aggregate reclaimable bytes. In particular, the
		// legacy image rows can't reliably account for shared layers.
		return result, nil
	}

	// The shared sampler supplies its own deadline. Reading disk usage on
	// hosts with large layer caches can outlast a normal API request.
	resp, err := c.DoStream(ctx, http.MethodGet, "/system/df?verbose=false", nil)
	if err != nil {
		return result, fmt.Errorf("request Docker disk usage: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("unexpected HTTP %d from Docker disk usage", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxDiskUsageResponse+1))
	if err != nil {
		return result, fmt.Errorf("read Docker disk usage: %w", err)
	}
	if len(raw) > maxDiskUsageResponse {
		return result, fmt.Errorf("disk usage response exceeds %d bytes", maxDiskUsageResponse)
	}

	type summary struct {
		Reclaimable *int64
	}
	var response struct {
		ImageUsage      summary
		ContainerUsage  summary
		VolumeUsage     summary
		BuildCacheUsage summary
	}
	if err := json.Unmarshal(raw, &response); err != nil {
		return result, fmt.Errorf("decode Docker disk usage: %w", err)
	}

	return DiskReclaimableBytes{
		Images:     response.ImageUsage.Reclaimable,
		Containers: response.ContainerUsage.Reclaimable,
		Volumes:    response.VolumeUsage.Reclaimable,
		BuildCache: response.BuildCacheUsage.Reclaimable,
	}, nil
}
