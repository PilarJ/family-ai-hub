-- min-compatible: 1
-- Explicit permission of a person to order work on a development project.
-- Nothing is granted implicitly, not even to the installation owner.
CREATE TABLE project_grants (
  id           uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  principal_id uuid NOT NULL REFERENCES principals(id),
  project      text NOT NULL,
  created_at   timestamptz NOT NULL DEFAULT now(),
  revoked_at   timestamptz
);
CREATE UNIQUE INDEX project_grants_active ON project_grants (principal_id, project) WHERE revoked_at IS NULL;
