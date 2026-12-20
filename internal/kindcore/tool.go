package kindcore

// Tool is an engine a command opened from engine.yaml and a model: an
// engine kind that runs elsewhere (another process) is reached as a tool
// process (KindTool turns its configuration into a client).
type Tool struct {
	Config   *Config
	Programs Programs
	Host     Host
	// Engine is the engine the kind opened; Executor is its executor, Store
	// the main store.
	Engine   Engine
	Executor Executor
	Store    UnitStore
	Close    func() error
}
