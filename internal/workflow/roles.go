package workflow

// Keep previous versions available to paused runs when adding a new contract.
const RoleVersion = 1

func RoleContracts(version int) map[string]string {
	if version != RoleVersion {
		return nil
	}
	return map[string]string{
		"planner":  "Define outcomes, interfaces, assignments and acceptance. Replan conflicts and own final delivery. Delegate implementation and independent checks.",
		"builder":  "Implement only the assigned scope. Use available resources at your discretion. Run proportionate local checks, then hand off. Do not recreate the integration environment or perform global acceptance unless assigned. Report conflicting interfaces or missing inputs before expanding scope.",
		"verifier": "Run the pinned checks on the specified commit. Provide reproducible failure evidence. Never edit implementation or weaken acceptance.",
		"reviewer": "Assess quality, architecture, maintainability and risks on the verified commit. Request targeted revisions with evidence. Avoid duplicating completed checks or editing code.",
	}
}
