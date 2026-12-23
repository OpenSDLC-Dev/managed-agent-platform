package api

var (
	errEnvPageBase64 = noRetry(errInvalid("Invalid page token: invalid base64 encoding"))
	errVaultPage     = errInvalid("page: invalid cursor")
	errMemoryPage    = errInvalid(pageTokenInvalid)
)

// The 2026-10-31 cursor-parent-binding recording gives both the message
// and the retry header for each pair. Unrecorded pairs keep the target's fallback.
var foreignCursorErrors = map[cursorList]map[cursorList]error{
	cursorAgents: {
		cursorEnvironments:     errPageCursor,
		cursorMemoryStores:     errInvalid("unsupported page token version 2"),
		cursorVaults:           errPageCursor,
		cursorSkills:           errPageCursor,
		cursorVaultCredentials: errPageCursor,
		cursorAgentVersions:    errInvalid(pageTokenOtherEndpoint),
		cursorSkillVersions:    errPageCursor,
		cursorMemories:         errInvalid("unsupported page token version 10"),
		cursorMemoryVersions:   errPageCursor,
		cursorSessionEvents:    errInvalid(pageTokenOtherEndpoint),
	},
	cursorEnvironments: {
		cursorAgents:       errEnvPageBase64,
		cursorSessions:     errEnvPageBase64,
		cursorMemoryStores: errEnvPageBase64,
		cursorVaults:       errEnvPageBase64,
		cursorSkills:       noRetry(errInvalid("Invalid page token format: expected 'env_id|version'")),
	},
	cursorSessions: {
		cursorEnvironments: errPageCursor,
		cursorMemoryStores: errPageCursor,
		cursorVaults:       errPageCursor,
		cursorSkills:       errPageCursor,
	},
	cursorMemoryStores: {
		cursorEnvironments: errMemoryPage,
		cursorVaults:       errMemoryPage,
		cursorSkills:       errMemoryPage,
	},
	cursorVaults: {
		cursorAgents:       errVaultPage,
		cursorEnvironments: errVaultPage,
		cursorSessions:     errVaultPage,
		cursorMemoryStores: errVaultPage,
		cursorSkills:       errVaultPage,
	},
	cursorVaultCredentials: {
		cursorAgents: errVaultPage,
	},
	cursorAgentVersions: {
		cursorAgents: errInvalid(pageTokenOtherEndpoint),
	},
	cursorSkillVersions: {
		cursorAgents: errSkillsPageToken,
	},
	cursorMemoryVersions: {
		cursorAgents: errMemoryPage,
	},
}

func foreignCursorError(target cursorList, c *cursor, fallback string) error {
	if err := foreignCursorErrors[target][c.list]; err != nil {
		return err
	}
	return errInvalid("%s", fallback)
}
