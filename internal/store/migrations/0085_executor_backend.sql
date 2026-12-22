CREATE TABLE executor_backend (
    singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
    backend_id text COLLATE "C" NOT NULL CHECK (btrim(backend_id) <> '')
);
