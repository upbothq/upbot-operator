package controller

import (
	"time"

	ctrl "sigs.k8s.io/controller-runtime"

	"github.com/upbothq/upbot-go-sdk"
)

// SetupIncidentContext starts the controllers that send what happens around the monitors to Upbot
// (pods killed or crash looping, Services without endpoints, rollouts, nodes in trouble, failing
// probes), and the sink that batches it to the API every flushInterval.
func SetupIncidentContext(mgr ctrl.Manager, api *upbot.APIClient, flushInterval time.Duration) error {
	sink := &EventSink{ApiClient: api, FlushInterval: flushInterval}
	if err := mgr.Add(sink); err != nil {
		return err
	}

	c := mgr.GetClient()
	for _, setup := range []func(ctrl.Manager) error{
		(&PodContextReconciler{Client: c, Sink: sink}).SetupWithManager,
		(&ServiceContextReconciler{Client: c, Sink: sink}).SetupWithManager,
		(&RolloutContextReconciler{Client: c, Sink: sink}).SetupWithManager,
		(&NodeContextReconciler{Client: c, Sink: sink}).SetupWithManager,
		(&WarningContextReconciler{Client: c, Sink: sink}).SetupWithManager,
	} {
		if err := setup(mgr); err != nil {
			return err
		}
	}
	return nil
}
