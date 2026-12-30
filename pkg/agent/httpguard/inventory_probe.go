package httpguard

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// accessManifest reads the access manifest of this node's home.
func (c *SystemCollector) accessManifest(ctx context.Context) (accessManifest, error) {
	files := c.cfg.AccessManifestFiles
	if c.cfg.HomeAccessManifest != nil {
		files = append([]string{c.cfg.HomeAccessManifest(ctx)}, files...)
	}
	return readFirstAccessManifest(files, c.cfg.ReadManifest)
}

// collectManifestServices projects the StackKit access manifest, when one is
// present. Service probes share one bounded budget and run with bounded
// concurrency, keeping a broken endpoint set from delaying the next heartbeat
// indefinitely.
func (c *SystemCollector) collectManifestServices(ctx context.Context, snapshot Snapshot) (Snapshot, error) {
	snapshot.ManifestObserved = false
	manifest, err := c.accessManifest(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return snapshot, nil
		}
		return Snapshot{}, err
	}
	snapshot.ManifestObserved = true
	applicationNames := make(map[string]string, len(manifest.Services))
	for _, service := range manifest.Services {
		applicationNames[strings.ToLower(strings.TrimSpace(firstNonEmpty(service.Key, service.Name)))] = firstNonEmpty(service.DisplayName, service.Name, service.Key)
	}
	snapshot.runtimeServices = append([]accessManifestRuntimeService(nil), manifest.RuntimeServices...)
	for index := range snapshot.runtimeServices {
		key := strings.ToLower(strings.TrimSpace(snapshot.runtimeServices[index].ApplicationKey))
		snapshot.runtimeServices[index].ApplicationDisplayName = applicationNames[key]
	}
	snapshot.ManifestServiceCount = len(manifest.Services)
	if len(manifest.RuntimeServices) > 0 {
		snapshot.ManifestServiceCount = len(manifest.RuntimeServices)
	}
	snapshot.StackKit = strings.TrimSpace(manifest.StackKit)
	snapshot.StackKitVersion = firstNonEmpty(manifest.StackKitVersion, manifest.Version)
	snapshot.StackKitMode = strings.TrimSpace(manifest.Mode)
	snapshot.Domain = strings.TrimSpace(manifest.Domain)
	snapshot.SignInOriginURL = strings.TrimSpace(manifest.SignInOriginURL)
	snapshot.HomeNames = manifest.homeNames()
	if len(manifest.Services) == 0 {
		return snapshot, nil
	}

	probeCtx, cancel := context.WithTimeout(ctx, c.cfg.ProbeBudget)
	defer cancel()
	type probeResult struct {
		service Service
		ok      bool
	}
	results := make([]probeResult, len(manifest.Services))
	jobs := make(chan int)
	workers := min(c.cfg.ProbeConcurrency, len(manifest.Services))
	var group sync.WaitGroup
	group.Add(workers)
	for range workers {
		go func() {
			defer group.Done()
			for index := range jobs {
				service, ok := c.probeService(probeCtx, manifest.Services[index], manifest, snapshot.StackKitVersion)
				results[index] = probeResult{service: service, ok: ok}
			}
		}()
	}
	for index := range manifest.Services {
		jobs <- index
	}
	close(jobs)
	group.Wait()
	for _, result := range results {
		if result.ok {
			snapshot.Services = append(snapshot.Services, result.service)
		}
	}
	return snapshot, nil
}

func (c *SystemCollector) probeService(ctx context.Context, observed accessManifestService, manifest accessManifest, stackKitVersion string) (Service, bool) {
	rawURL := strings.TrimSpace(observed.URL)
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return Service{}, false
	}
	status := "unhealthy"
	health := map[string]any{"source": "http-probe"}
	reqCtx, cancel := context.WithTimeout(ctx, c.cfg.ProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, parsed.String(), nil)
	if err == nil {
		client := c.probeClient
		// Not every part of a home is published, and one that is not would read as
		// broken from the internet, so the home's own router is asked first.
		if net.ParseIP(parsed.Hostname()) == nil && (endpointVisibility(parsed.Hostname()) == "local" || manifest.ownName(parsed.Hostname())) {
			client = c.routerClient
		}
		resp, probeErr := client.Do(req)
		if client != c.probeClient && (probeErr != nil || resp.StatusCode == http.StatusNotFound) {
			// No router on this host, or one that does not know the name: it may
			// belong to another server.
			if other, otherErr := c.probeClient.Do(req); otherErr == nil {
				if probeErr == nil {
					_ = resp.Body.Close()
				}
				resp, probeErr = other, nil
			}
		}
		if probeErr == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
			_ = resp.Body.Close()
			health["status_code"] = resp.StatusCode
			if healthyProbeStatus(resp.StatusCode) {
				status = "healthy"
				health["healthy"] = true
			} else if reachableProbeStatus(resp.StatusCode) {
				status = "reachable"
				health["auth_or_redirect_required"] = true
			} else {
				health["healthy"] = false
			}
		} else {
			health["error_class"] = "transport"
			health["healthy"] = false
		}
	} else {
		health["healthy"] = false
	}
	health["status"] = status
	key := firstNonEmpty(observed.Key, observed.Name)
	name := firstNonEmpty(observed.DisplayName, observed.Name, key)
	opened := manifest.personURL(observed, parsed)
	endpoint := Endpoint{
		URL:        opened,
		Visibility: endpointVisibility(parsed.Hostname()),
		Provenance: "stackkit-access-manifest",
		Kind:       "web",
		Health:     status,
		TargetType: "direct",
	}
	return Service{
		ID:              key,
		ServiceID:       key,
		Key:             key,
		Name:            name,
		Status:          status,
		Source:          serviceregistry.SourceStackKitsInventory,
		URL:             opened,
		Instance:        "default",
		StackKitVersion: stackKitVersion,
		DesiredState:    strings.ToLower(strings.TrimSpace(observed.DesiredState)),
		Actions:         append([]string(nil), observed.AllowedActions...),
		EvidenceRef:     strings.TrimSpace(observed.EvidenceRef),
		Health:          health,
		Endpoints:       []Endpoint{endpoint},
	}, key != ""
}

func healthyProbeStatus(status int) bool {
	return status >= http.StatusOK && status < http.StatusMultipleChoices
}

func reachableProbeStatus(status int) bool {
	return (status >= http.StatusMultipleChoices && status < http.StatusBadRequest) || status == http.StatusUnauthorized || status == http.StatusForbidden
}

func endpointVisibility(hostname string) string {
	hostname = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(hostname), "."))
	ip := net.ParseIP(hostname)
	if hostname == "home" || strings.HasSuffix(hostname, ".home") || hostname == "localhost" || strings.HasSuffix(hostname, ".localhost") || (ip != nil && (ip.IsLoopback() || ip.IsPrivate())) {
		return "local"
	}
	return "public"
}
