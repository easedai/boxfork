package chart

import (
	"slices"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
)

// One operator runs at a time, also during a rollout: two operators that
// disagree about a move could each delete one of the two pods of a
// sandbox. The old pod stops before the new pod starts, and each operator
// waits for the lease of its release before it reconciles.
func TestOneOperatorRunsAtATime(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			objs := r.render(t, "")
			var d appsv1.Deployment
			if !find(t, objs, "Deployment", release+"-operator", &d) {
				t.Fatal("no Deployment of the operator")
			}
			if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 || d.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
				t.Errorf("replicas %v, strategy %+v; want 1 and Recreate", d.Spec.Replicas, d.Spec.Strategy)
			}
			if a := args(objs, release+"-operator"); !slices.Contains(a, "--leader-elect") {
				t.Errorf("operator arguments %v lack --leader-elect", a)
			}
			got := rules(t, objs, release+"-operator")
			for _, want := range []string{
				"coordination.k8s.io/leases:create",
				"coordination.k8s.io/leases:get,update" + release + "-boxfork-operator",
				"/events:create,patch",
			} {
				if !slices.Contains(got, want) {
					t.Errorf("operator rights %v lack %s", got, want)
				}
			}
		})
	}
}

// The API service is told the Secret and the key that its BOXFORK_API_KEY
// comes from, so that its answer to a wrong key names the right ones: the
// Secret that the chart makes, or a Secret of your own.
func TestTheAPIServiceKnowsTheSecretOfItsKey(t *testing.T) {
	for _, c := range []struct{ name, values, secret, key string }{
		{"the Secret of the chart", "", release + "-api-key", "api-key"},
		{"a Secret of your own", "api:\n  apiKey: {existingSecret: my-keys, key: boxfork.key}\n", "my-keys", "boxfork.key"},
	} {
		for _, r := range renderers() {
			t.Run(c.name+"/"+r.name, func(t *testing.T) {
				objs := r.render(t, c.values)
				api := apiDeployment(t, objs).Containers[0]
				var from *corev1.SecretKeySelector
				for _, e := range api.Env {
					if e.Name == "BOXFORK_API_KEY" && e.ValueFrom != nil {
						from = e.ValueFrom.SecretKeyRef
					}
				}
				if from == nil || from.Name != c.secret || from.Key != c.key {
					t.Fatalf("BOXFORK_API_KEY comes from %+v, want the key %s of the Secret %s", from, c.key, c.secret)
				}
				for _, want := range []string{"--api-key-secret=" + c.secret, "--api-key-secret-key=" + c.key} {
					if !slices.Contains(api.Args, want) {
						t.Errorf("the arguments of the API service %v lack %s", api.Args, want)
					}
				}
				mine := c.values != ""
				if made := find(t, objs, "Secret", c.secret, &corev1.Secret{}); made == mine {
					t.Errorf("the chart makes the Secret %s: %v, want %v", c.secret, made, !mine)
				}
			})
		}
	}
}

// The API service watches the Sandboxes: each open command looks at its
// Sandbox for a move in the cache that the watch keeps.
func TestTheAPIServiceWatchesTheSandboxes(t *testing.T) {
	for _, r := range renderers() {
		t.Run(r.name, func(t *testing.T) {
			if got := rules(t, r.render(t, ""), release+"-api"); !slices.Contains(got, "boxfork.dev/sandboxes:get,list,watch,create,delete") {
				t.Errorf("API service rights %v lack the watch of Sandboxes", got)
			}
		})
	}
}
