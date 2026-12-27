-- Remember the operator-approved layer across an executor restart or a
-- removed mapping. A NULL package key means ordinary installs have taken over.
SET LOCAL lock_timeout = '2s';
CREATE TABLE session_package_images (
    workspace_id text NOT NULL,
    session_id text NOT NULL,
    instance_id text NOT NULL CHECK (instance_id <> ''),
    base_digest text NOT NULL,
    image text NOT NULL CHECK (image <> ''),
    package_key text CHECK (package_key ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (workspace_id, session_id),
    FOREIGN KEY (workspace_id, session_id) REFERENCES sessions(workspace_id, id) ON DELETE CASCADE
);
-- A create can succeed after the caller loses its reply. Keep each
-- outstanding selection until an instance wins and is durably bound.
CREATE TABLE session_package_image_intents (
    workspace_id text NOT NULL,
    session_id text NOT NULL,
    intent_id text NOT NULL CHECK (intent_id <> ''),
    base_digest text NOT NULL,
    image text NOT NULL CHECK (image <> ''),
    package_key text NOT NULL CHECK (package_key ~ '^[0-9a-f]{64}$'),
    PRIMARY KEY (workspace_id, session_id, intent_id),
    UNIQUE (workspace_id, session_id, package_key, image),
    FOREIGN KEY (workspace_id, session_id) REFERENCES sessions(workspace_id, id) ON DELETE CASCADE
);
SET LOCAL lock_timeout TO DEFAULT;
