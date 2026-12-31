package ai

type Input struct {
	Reason string
	Events string
	Logs   string
	// InitContainer says whether the failing container is an init container.
	InitContainer bool
}

type Advice struct {
	Problem    string   `json:"problem"`
	Reason     string   `json:"reason"`
	Suggestion string   `json:"suggestion"`
	Action     string   `json:"action"`
	Evidence   []string `json:"evidence"`
}

// Diagnose uses Kubernetes status as evidence; logs alone do not authorize a change.
// This deterministic baseline deliberately does not call an external AI service.
func Diagnose(input Input) Advice {
	advice := Advice{
		Problem:    "Unclassified workload failure",
		Reason:     "The available status does not establish a root cause.",
		Suggestion: "Review container logs, workload configuration, and recent changes.",
		Action:     "investigate",
		Evidence:   []string{"Observed Kubernetes reason: " + input.Reason},
	}
	switch input.Reason {
	case "OOMKilled":
		advice.Problem = "Container killed due to memory pressure"
		advice.Reason = "Kubernetes reported OOMKilled; determine whether the cause is a container limit or node pressure."
		advice.Suggestion = "Compare memory usage, limits, node pressure, and workload behavior before proposing a bounded memory change."
	case "ImagePullFailure":
		advice.Problem = "Container image could not be pulled"
		advice.Reason = "Kubernetes reported ImagePullBackOff or ErrImagePull; the image, credentials, or registry connectivity may be responsible."
		advice.Suggestion = "Verify the exact image reference, registry access, and imagePullSecrets. Preserve the intended application image."
		advice.Action = "fix_image"
	case "CrashLoopBackOff":
		advice.Problem = "Container repeatedly exits"
		advice.Reason = "CrashLoopBackOff describes restart backoff, not the underlying cause."
		advice.Suggestion = "Inspect previous container logs, exit reason, startup command, configuration, and probes."
	case "CreateContainerConfigError", "CreateContainerError", "RunContainerError":
		advice.Problem = "Container could not start"
		advice.Reason = "Kubernetes reported a container configuration or startup error."
		advice.Suggestion = "Inspect referenced ConfigMaps and Secrets, mounts, command, and image compatibility."
	case "Unschedulable":
		advice.Problem = "Pod cannot be scheduled"
		advice.Reason = "The PodScheduled condition reports Unschedulable."
		advice.Suggestion = "Inspect resource requests, node capacity, affinity, taints, and persistent volume constraints."
	}
	if input.Events != "" {
		advice.Evidence = append(advice.Evidence, "Recent Pod events were collected; raw messages are not persisted.")
	}
	if input.Logs != "" {
		advice.Evidence = append(advice.Evidence, "Bounded container logs were collected; raw logs are not persisted.")
	}
	return advice
}
