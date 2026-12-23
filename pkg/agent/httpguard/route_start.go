package httpguard

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kombifyio/homelab/pkg/serviceregistry"
)

// routeStartWindow is how long an application may leave its own address
// unanswered because it is still starting. It counts from the first
// measurement that failed, never from a container's uptime: a container that
// keeps crashing has "just started" over and over.
const routeStartWindow = 5 * time.Minute

// routeStarts remembers every address that does not answer. A restarted Guard
// grants one new window at most.
type routeStarts struct {
	mu        sync.Mutex
	addresses map[string]routeRecord
}

type routeRecord struct {
	// failing is when the current outage was first measured.
	failing time.Time
	// broken ends the patience: the address stays failed until it answers or
	// somebody starts the application again.
	broken bool
	// starts is how the application's containers had come to run when they were
	// last measured; nil until Docker answered once.
	starts map[string]containerStart
}

// containerStart is Docker's own account of how a container came to run. The
// start is only ever compared for being the same one, never for being earlier
// or later, so the server's clock may be wrong or be set in between.
type containerStart struct {
	at string
	// restarts counts the starts by the container's restart policy since
	// somebody last asked for one.
	restarts int
}

// settle tells an address that does not answer YET from one that does not
// answer. The home's router routes to a container only once it is healthy, so
// the address of an application that was just restarted answers with an error
// although nothing is wrong. That measurement says "starting" while the
// application's own containers are measured starting and none of them is
// measured stopped or failed. Everything else stays the failure it is.
//
// starts is asked only about an application whose address does not answer.
func (r *routeStarts) settle(services []Service, now time.Time, starts func() map[string]containerStart) {
	r.mu.Lock()
	defer r.mu.Unlock()
	starts = sync.OnceValue(starts)
	addresses := make(map[string]routeRecord, len(r.addresses))
	for index := range services {
		service := &services[index]
		if !routeFails(*service) {
			continue
		}
		key := strings.ToLower(strings.TrimSpace(service.Key))
		record, known := r.addresses[key]
		if !known {
			record.failing = now
		}
		containers, starting := applicationContainers(services, *service)
		// Without a measured container nothing says how the application does.
		if len(containers) > 0 {
			current := startsOf(containers, starts())
			if startedBySomebody(record.starts, current) {
				record.failing, record.broken = now, false
			} else if !starting || now.Sub(record.failing) >= routeStartWindow {
				record.broken = true
			}
			if current != nil {
				record.starts = current
			}
		}
		addresses[key] = record
		if starting && !record.broken {
			markRouteStarting(service)
		}
	}
	r.addresses = addresses
}

// routeFails reads what the addresses of the home's access manifest answered.
func routeFails(service Service) bool {
	return service.Source == serviceregistry.SourceStackKitsInventory &&
		slices.ContainsFunc(service.Endpoints, func(endpoint Endpoint) bool {
			return endpoint.Health == string(serviceregistry.HealthUnhealthy)
		})
}

// applicationContainers lists the long-running containers of the application an
// address belongs to and says whether they are starting: at least one is, and
// none is stopped or failed. The access manifest lists an address under its
// application's key; a container it does not declare may carry the same one.
func applicationContainers(services []Service, address Service) (containers []string, starting bool) {
	application := strings.TrimSpace(firstNonEmpty(address.ApplicationKey, address.Key))
	down := false
	for _, service := range services {
		if service.ContainerID == "" || strings.EqualFold(service.Lifecycle, "one_shot") ||
			service.OperationalImpact == undeclaredImpact ||
			!strings.EqualFold(strings.TrimSpace(service.ApplicationKey), application) {
			continue
		}
		containers = append(containers, service.ContainerID)
		health, _ := service.Health[discoveryHealthKeyDocker].(string)
		switch {
		case service.Status == string(serviceregistry.ObservedStarting):
			starting = true
		case service.Status != string(serviceregistry.ObservedRunning),
			health == string(serviceregistry.HealthUnhealthy):
			down = true
		// A container that turned healthy a moment ago counts too: the address
		// was asked before the container, and the router follows the container.
		case health == string(serviceregistry.HealthStarting), service.justStarted:
			starting = true
		}
	}
	return containers, starting && !down
}

func startsOf(containers []string, all map[string]containerStart) map[string]containerStart {
	var starts map[string]containerStart
	for _, id := range containers {
		if start, known := all[id]; known {
			if starts == nil {
				starts = make(map[string]containerStart, len(containers))
			}
			starts[id] = start
		}
	}
	return starts
}

// startedBySomebody: one of the containers runs from another start than at the
// last measurement, and its restart policy, which counts its own starts up, did
// not make it. This is what separates the restart of a hung application, which
// gets a fresh window, from the next round of a crash loop.
func startedBySomebody(before, now map[string]containerStart) bool {
	if before == nil {
		return false
	}
	for id, start := range now {
		if start.at != before[id].at && start.restarts <= before[id].restarts {
			return true
		}
	}
	return false
}

// containerStarts asks the engine how the containers came to run. An engine
// that does not answer is missing evidence: nobody gets a new window.
func (d *hostDiscovery) containerStarts(ctx context.Context) map[string]containerStart {
	if d == nil || d.cfg.Disabled || d.cfg.StartsProbe == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, terminalProbeTimeout)
	defer cancel()
	output, err := d.cfg.StartsProbe(ctx)
	if err != nil {
		return nil
	}
	starts := make(map[string]containerStart)
	for line := range strings.Lines(string(output)) {
		if fields := strings.Fields(line); len(fields) == 3 {
			if restarts, err := strconv.Atoi(fields[1]); err == nil {
				starts[fields[0]] = containerStart{at: fields[2], restarts: restarts}
			}
		}
	}
	return starts
}

func markRouteStarting(service *Service) {
	starting := string(serviceregistry.HealthStarting)
	for index := range service.Endpoints {
		if service.Endpoints[index].Health == string(serviceregistry.HealthUnhealthy) {
			service.Endpoints[index].Health = starting
		}
	}
	// A row that is only the address carries the address' measurement as its
	// own; a row with a container keeps what the container says.
	if service.ContainerID == "" {
		service.Status = starting
		service.Health["status"] = starting
		delete(service.Health, "healthy")
	}
}

// dockerJustStarted reads the uptime `docker ps` prints: less than two minutes.
// It is the only evidence of a container without a HEALTHCHECK, which never
// says it is starting. Docker prints "Up About a minute" for the second one.
func dockerJustStarted(status string) bool {
	uptime, up := strings.CutPrefix(strings.ToLower(strings.TrimSpace(status)), "up ")
	if !up {
		return false
	}
	uptime, _, _ = strings.Cut(uptime, " (")
	return uptime == "about a minute" || strings.HasSuffix(uptime, " second") || strings.HasSuffix(uptime, " seconds") ||
		uptime == "less than a second"
}
