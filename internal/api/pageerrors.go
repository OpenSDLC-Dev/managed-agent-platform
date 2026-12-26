package api

import "errors"

// The page-token recordings distinguish Cache-Control from the retry
// hint. Keep the headers on individual refusals, including nested lists.
func uncachedPage(err error) error {
	return &apiErrorWithHeaders{err: err, headers: map[string]string{"Cache-Control": "no-store"}}
}

// Preserve limit errors and decoded positions rejected by workspace or
// storage checks. Only an undecodable token takes the recorded headers.
func pageParseError(err error) error {
	if errors.Is(err, errPageDecode) {
		return uncachedPage(err)
	}
	return err
}

// The memories and store lists use the same wording for both syntax
// errors and positions that cannot be used in this workspace.
func memoryPageParseError(err error) error {
	if errors.Is(err, errPageDecode) {
		return errMemoryPage
	}
	if errors.Is(err, errPageCursor) {
		return errInvalid(pageTokenInvalid)
	}
	return err
}

// Both recorded depth mismatches used forward memory cursors. Local
// reverse or non-memory positions keep the plain error.
func memoryPositionError(c *cursor) error {
	if c.list == cursorMemories && c.dir == dirNext && !c.versioned && !c.seqKeyed {
		return errMemoryMismatch
	}
	return foreignCursorError(cursorMemories, c, memoryCursorMismatch)
}

var (
	errBadCursor      = uncachedPage(errPageCursor)
	errOtherEndpoint  = uncachedPage(errInvalid(pageTokenOtherEndpoint))
	errMemoryMismatch = uncachedPage(errInvalid(memoryCursorMismatch))
	errEnvPageBase64  = noRetry(errInvalid("Invalid page token: invalid base64 encoding"))
	errVaultPage      = uncachedPage(errInvalid("page: invalid cursor"))
	errMemoryPage     = uncachedPage(errInvalid(pageTokenInvalid))
)

// The October 31 matrix gives the message and headers for each pair.
// Unrecorded pairs keep the target's fallback.
var foreignCursorErrors = map[cursorList]map[cursorList]error{
	cursorAgents: {
		cursorSessions:         uncachedPage(errInvalid(pageTokenEmptyCursor)),
		cursorEnvironments:     errBadCursor,
		cursorMemoryStores:     uncachedPage(errInvalid("unsupported page token version 2")),
		cursorVaults:           errBadCursor,
		cursorSkills:           errBadCursor,
		cursorVaultCredentials: errBadCursor,
		cursorAgentVersions:    errOtherEndpoint,
		cursorSkillVersions:    errBadCursor,
		cursorMemories:         uncachedPage(errInvalid("unsupported page token version 10")),
		cursorMemoryVersions:   errBadCursor,
		cursorSessionEvents:    errOtherEndpoint,
	},
	cursorEnvironments: {
		cursorAgents:       errEnvPageBase64,
		cursorSessions:     errEnvPageBase64,
		cursorMemoryStores: errEnvPageBase64,
		cursorVaults:       errEnvPageBase64,
		cursorSkills:       noRetry(errInvalid("Invalid page token format: expected 'env_id|version'")),
	},
	cursorSessions: {
		cursorAgents:       errOtherEndpoint,
		cursorEnvironments: errBadCursor,
		cursorMemoryStores: errBadCursor,
		cursorVaults:       errBadCursor,
		cursorSkills:       errBadCursor,
	},
	cursorMemoryStores: {
		cursorAgents:       errMemoryMismatch,
		cursorSessions:     errMemoryMismatch,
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
		cursorAgents: errOtherEndpoint,
	},
	cursorSkillVersions: {
		cursorAgents: errSkillsPageToken,
	},
	cursorSessionEvents: {
		cursorAgents: errOtherEndpoint,
	},
	cursorMemories: {
		cursorAgents: errMemoryMismatch,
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
