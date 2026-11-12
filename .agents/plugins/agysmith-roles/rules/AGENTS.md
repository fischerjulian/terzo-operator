# AgySmith Roles Canon Rules (`po`, `arch`, `pm`)

1. **Read-Only Canon Separation:** Treat `../DataSmithOS` as strictly read-only at runtime.
2. **Role Separation:**
   - `po` owns mission framing and structural slice entries in `.agentsmith/plan.md`.
   - `arch` authors declarative `schema_version: 3` handoffs in `.agentsmith/handoffs/<handoff_id>.yaml` (`boundaries_and_interfaces`, `constraints_invariants`, `acceptance_tests`).
   - `Reconciler` + `Translator` + `DevRunner` execute deterministically in Python without LLM re-authoring.
3. **Diary-vs-Reality Rule:** Never report mission or cluster status from memory. Always invoke the `agysmith_status` MCP tool in the current turn.
