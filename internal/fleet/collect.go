package fleet

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/bbockelm/htc-llm-router/internal/config"
	"github.com/bbockelm/htc-llm-router/internal/perf"
	"github.com/bbockelm/htc-llm-router/internal/sched"
)

// Collector reports the current state of the scheduler and the fleet on every
// scrape.
type Collector struct {
	Fleet  *Fleet
	Sched  *sched.Scheduler
	Book   *perf.Book
	Models []*config.Model
	// Users turns on the per-user series.
	Users bool
}

func desc(name, help string, labels ...string) *prometheus.Desc {
	return prometheus.NewDesc("htc_llm_"+name, help, labels, nil)
}

var (
	descQueued   = desc("queued_requests", "Requests waiting for a worker.", "model", "class")
	descWork     = desc("queued_gpu_seconds", "Expected cost of the waiting requests, in normalized GPU-seconds.", "model", "class")
	descOldest   = desc("oldest_queued_seconds", "Age of the longest-waiting request.", "model", "class")
	descRate     = desc("offered_gpus", "Arriving work, in normalized GPUs.", "model", "class")
	descCapacity = desc("capacity_gpus", "Capacity in service, in normalized GPUs.", "model")
	descGrowable = desc("growable", "1 while more workers can be added; at 0 users are throttled.", "model")
	descWorkers  = desc("workers", "Worker jobs, by state.", "model", "deployment", "state")
	descInflight = desc("worker_inflight", "Requests running on a worker.", "model", "worker", "machine", "hardware")
	descSlots    = desc("worker_slots", "Requests a worker can run at once.", "model", "worker", "machine", "hardware")
	descHealth   = desc("worker_speed_ratio", "A worker's observed speed over its profile's, averaged.", "model", "worker", "machine", "hardware")
	descPrefill  = desc("profile_prefill_tokens_per_second", "Profiled prompt speed.", "model", "hardware", "deployment")
	descDecode   = desc("profile_decode_tokens_per_second", "Profiled output speed with every slot busy.", "model", "hardware", "deployment")
	descStartup  = desc("profile_startup_seconds", "Usual time from job start to ready.", "model", "hardware", "deployment")
	descBench    = desc("profile_benchmark_timestamp_seconds", "When the profile was last benchmarked.", "model", "hardware", "deployment")

	descSlotSecs    = desc("slot_seconds_total", "Time integral of the slots in service.", "model")
	descBusySecs    = desc("busy_slot_seconds_total", "Time integral of the slots running a request.", "model", "class")
	descWaitSecs    = desc("queue_occupied_seconds_total", "Time during which at least one request was waiting.", "model", "class")
	descQueuedUsers = desc("queued_users", "Users with waiting requests.", "model", "class")
	descOwedAll     = desc("owed_gpu_seconds", "Normalized GPU-seconds by which all users behind their fair share are behind.", "model", "class")

	descUsage      = desc("user_average_gpus", "Decayed average of normalized GPUs used while others waited, which sets a user's priority.", "model", "user")
	descUserGot    = desc("user_gpu_seconds_total", "Normalized GPU-seconds used.", "model", "class", "user")
	descUserFair   = desc("user_fair_gpu_seconds_total", "Normalized GPU-seconds the user would have used had the class's share of the model been divided by weight at every moment.", "model", "class", "user")
	descUserOwed   = desc("user_owed_gpu_seconds", "Normalized GPU-seconds a user's unfinished requests are behind the fair share of their class; negative when ahead.", "model", "class", "user")
	descUserQueued = desc("user_queued_requests", "Requests waiting for a worker.", "model", "user")
	descUserRuns   = desc("user_running_requests", "Requests on a worker.", "model", "user")
	descUserWait   = desc("user_queue_wait_seconds", "Time from arrival to the first worker.", "model", "class", "user")
)

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descQueued, descWork, descOldest, descRate, descCapacity, descGrowable, descWorkers,
		descInflight, descSlots, descHealth, descPrefill, descDecode, descStartup, descBench,
		descSlotSecs, descBusySecs, descWaitSecs, descQueuedUsers, descOwedAll,
		descUsage, descUserGot, descUserFair, descUserOwed, descUserQueued, descUserRuns, descUserWait} {
		ch <- d
	}
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	gauge := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, v, labels...)
	}
	counter := func(d *prometheus.Desc, v float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.CounterValue, v, labels...)
	}
	for _, m := range c.Models {
		st := c.Sched.Stats(m.Name)
		for _, cl := range sched.Classes {
			gauge(descQueued, float64(st.Queued[cl]), m.Name, cl.String())
			gauge(descWork, st.QueuedWork[cl], m.Name, cl.String())
			gauge(descOldest, st.Oldest[cl].Seconds(), m.Name, cl.String())
			gauge(descRate, st.Rate[cl], m.Name, cl.String())
			gauge(descQueuedUsers, float64(st.QueuedUsers[cl]), m.Name, cl.String())
			counter(descBusySecs, st.Load.Busy[cl], m.Name, cl.String())
			counter(descWaitSecs, st.Load.Waiting[cl], m.Name, cl.String())
		}
		counter(descSlotSecs, st.Load.SlotSeconds, m.Name)
		owed := map[sched.Class]float64{}
		for _, u := range st.Users {
			for cl, cs := range u.Classes {
				owed[cl] += max(cs.Owed, 0)
				if c.Users {
					l := []string{m.Name, cl.String(), u.User}
					counter(descUserGot, cs.Got, l...)
					counter(descUserFair, cs.Fair, l...)
					gauge(descUserOwed, cs.Owed, l...)
					ch <- prometheus.MustNewConstSummary(descUserWait, cs.Started, cs.Waited, nil, l...)
				}
			}
			if c.Users {
				gauge(descUsage, u.GPUs, m.Name, u.User)
				gauge(descUserQueued, float64(u.Queued), m.Name, u.User)
				gauge(descUserRuns, float64(u.Running), m.Name, u.User)
			}
		}
		for _, cl := range sched.Classes {
			gauge(descOwedAll, owed[cl], m.Name, cl.String())
		}
		capacity := 0.0
		for _, w := range st.Workers {
			l := []string{m.Name, w.ID, w.Machine, w.Key.Hardware}
			gauge(descInflight, float64(w.Inflight), l...)
			gauge(descSlots, float64(w.Slots), l...)
			gauge(descHealth, w.Health, l...)
			if w.State == sched.Ready.String() {
				capacity += w.Speed
			}
		}
		gauge(descCapacity, capacity, m.Name)
		growable := 0.0
		if c.Fleet.Outlook(m.Name).Growable {
			growable = 1
		}
		gauge(descGrowable, growable, m.Name)
	}
	type group struct{ model, deployment, state string }
	groups := map[group]int{}
	for _, m := range c.Models {
		for _, d := range m.Deployments {
			groups[group{m.Name, d.Name, "idle"}] = 0
			groups[group{m.Name, d.Name, "starting"}] = 0
			groups[group{m.Name, d.Name, "in_service"}] = 0
		}
	}
	for _, w := range c.Fleet.Members() {
		state := "starting"
		switch {
		case w.State == "removing":
			state = "removing"
		case w.InService:
			state = "in_service"
		case w.JobState == "idle" && w.State == "waiting":
			state = "idle"
		}
		groups[group{w.Model, w.Deployment, state}]++
	}
	for g, n := range groups {
		gauge(descWorkers, float64(n), g.model, g.deployment, g.state)
	}
	for _, p := range c.Book.All() {
		l := []string{p.Model, p.Hardware, p.Deployment}
		gauge(descPrefill, p.PrefillTPS, l...)
		gauge(descDecode, p.Capacity(), l...)
		gauge(descStartup, p.StartupSeconds, l...)
		gauge(descBench, float64(p.BenchmarkedAt.Unix()), l...)
	}
}
