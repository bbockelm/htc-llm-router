package api

import (
	"github.com/PelicanPlatform/classad/classad"
)

// Publish adds the router's models and their state to a collector ad. url is
// where clients reach the API.
func (s *Server) Publish(ad *classad.ClassAd, url string) {
	ad.InsertAttrString("LLMRouterInstance", s.Config.Instance)
	ad.InsertAttrString("LLMRouterURL", url)
	var names, models []classad.Value
	var workers, running, queued int64
	for _, e := range s.entries(nil) {
		if e.Root != "" {
			continue
		}
		m := s.Config.Model(e.ID)
		a := e.Availability
		names = append(names, classad.NewStringValue(e.ID))
		ma := classad.New()
		ma.InsertAttrString("Name", e.ID)
		ma.InsertValue("Aliases", stringList(m.Aliases))
		ma.InsertValue("APIs", stringList(e.APIs))
		ma.InsertAttr("ContextLength", int64(e.ContextLength))
		ma.InsertAttrString("State", a.State)
		ma.InsertAttr("Workers", int64(a.Workers))
		ma.InsertAttr("PendingWorkers", int64(a.Pending))
		ma.InsertAttr("Slots", int64(a.Slots))
		ma.InsertAttr("RunningRequests", int64(a.Running))
		ma.InsertAttr("QueuedRequests", int64(a.Queued))
		models = append(models, classad.NewClassAdValue(ma))
		workers += int64(a.Workers)
		running += int64(a.Running)
		queued += int64(a.Queued)
	}
	ad.InsertValue("LLMModels", classad.NewListValue(names))
	ad.InsertValue("LLMModelAds", classad.NewListValue(models))
	ad.InsertAttr("LLMWorkers", workers)
	ad.InsertAttr("LLMRunningRequests", running)
	ad.InsertAttr("LLMQueuedRequests", queued)
}

func stringList(l []string) classad.Value {
	out := make([]classad.Value, len(l))
	for i, s := range l {
		out[i] = classad.NewStringValue(s)
	}
	return classad.NewListValue(out)
}
