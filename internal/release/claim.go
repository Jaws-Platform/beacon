package release

// Actions a Worker can be told to take.
const (
	ActionPrepare = "prepare"
	ActionDeploy  = "deploy"
	ActionCheck   = "check"
	ActionObserve = "observe"
	ActionRestore = "restore"
)
