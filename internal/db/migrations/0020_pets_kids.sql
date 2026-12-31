-- min-compatible: 9
-- Care of pets and children's chores.

CREATE TABLE pets (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  species   text NOT NULL DEFAULT '',
  note      text NOT NULL DEFAULT ''
);

-- A repeated care entered by a person. Its tasks are tasks "about" it.
CREATE TABLE pet_plans (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  pet_id    uuid NOT NULL REFERENCES pets(object_id) ON DELETE CASCADE,
  type      text NOT NULL CHECK (type IN ('feeding','walk','care','vet')),
  slot      text NOT NULL DEFAULT '',
  active    boolean NOT NULL DEFAULT true,
  series_id uuid REFERENCES objects(id) ON DELETE SET NULL -- the repetition the plan made
);
CREATE INDEX pet_plans_pet ON pet_plans (pet_id);

CREATE TABLE pet_logs (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  pet_id    uuid NOT NULL REFERENCES pets(object_id) ON DELETE CASCADE,
  type      text NOT NULL CHECK (type IN ('feeding','walk','care','vet')),
  slot      text NOT NULL DEFAULT '',
  on_day    date NOT NULL,
  at        timestamptz NOT NULL,
  state     text NOT NULL CHECK (state IN ('done','skipped','void')),
  actor_id  uuid NOT NULL REFERENCES principals(id),
  note      text NOT NULL DEFAULT '',
  extra     boolean NOT NULL DEFAULT false, -- a separate portion, said so
  auto      boolean NOT NULL DEFAULT false, -- written by completing a task
  todo_id   uuid REFERENCES objects(id) ON DELETE SET NULL
);
CREATE INDEX pet_logs_pet ON pet_logs (pet_id, on_day DESC, at DESC);
CREATE UNIQUE INDEX pet_logs_todo ON pet_logs (todo_id) WHERE todo_id IS NOT NULL;
-- One record of one meal (walk, care) a day, however many confirm it at once.
CREATE UNIQUE INDEX pet_logs_slot ON pet_logs (pet_id, type, slot, on_day) WHERE slot <> '' AND NOT extra AND state <> 'void';

-- Vaccinations and other terms, only as somebody confirmed them.
CREATE TABLE pet_terms (
  pet_id       uuid NOT NULL REFERENCES pets(object_id) ON DELETE CASCADE,
  label        text NOT NULL,
  due_on       date NOT NULL,
  confirmed_by uuid NOT NULL REFERENCES principals(id),
  confirmed_at timestamptz NOT NULL,
  todo_id      uuid REFERENCES objects(id) ON DELETE SET NULL,
  PRIMARY KEY (pet_id, label)
);

CREATE TABLE pet_stock (
  pet_id     uuid NOT NULL REFERENCES pets(object_id) ON DELETE CASCADE,
  name       text NOT NULL,
  quantity   numeric(10,2) NOT NULL CHECK (quantity >= 0),
  unit       text NOT NULL DEFAULT '',
  low_at     numeric(10,2),
  low_since  timestamptz, -- when the quantity fell to low_at, empty once refilled
  updated_by uuid NOT NULL REFERENCES principals(id),
  updated_at timestamptz NOT NULL,
  PRIMARY KEY (pet_id, name)
);

CREATE TABLE kids_chores (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  icon      text NOT NULL,
  points    int NOT NULL CHECK (points BETWEEN 0 AND 1000),
  approval  boolean NOT NULL,
  children  uuid[] NOT NULL,
  active    boolean NOT NULL DEFAULT true
);

-- How the completion of one task of a chore stands.
CREATE TABLE kids_completions (
  todo_id     uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  chore_id    uuid NOT NULL REFERENCES kids_chores(object_id) ON DELETE CASCADE,
  state       text NOT NULL CHECK (state IN ('pending','approved','rejected','withdrawn')),
  children    uuid[] NOT NULL,
  points      int NOT NULL,
  round       int NOT NULL DEFAULT 1,
  done_by     uuid NOT NULL REFERENCES principals(id),
  done_at     timestamptz NOT NULL,
  decided_by  uuid REFERENCES principals(id),
  decided_at  timestamptz
);
CREATE INDEX kids_completions_waiting ON kids_completions (chore_id) WHERE state = 'pending';

CREATE TABLE kids_rewards (
  object_id uuid PRIMARY KEY REFERENCES objects(id) ON DELETE CASCADE,
  icon      text NOT NULL,
  price     int NOT NULL CHECK (price BETWEEN 1 AND 100000),
  active    boolean NOT NULL DEFAULT true
);

CREATE TABLE kids_requests (
  id         uuid PRIMARY KEY DEFAULT gen_random_uuid(),
  reward_id  uuid NOT NULL REFERENCES kids_rewards(object_id) ON DELETE CASCADE,
  child_id   uuid NOT NULL REFERENCES principals(id),
  price      int NOT NULL,
  state      text NOT NULL CHECK (state IN ('pending','given','refused')),
  asked_at   timestamptz NOT NULL,
  decided_by uuid REFERENCES principals(id),
  decided_at timestamptz
);
CREATE UNIQUE INDEX kids_requests_waiting ON kids_requests (reward_id, child_id) WHERE state = 'pending';

-- Points: rows are only added, a mistake is another row.
CREATE TABLE kids_points (
  id         bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  child_id   uuid NOT NULL REFERENCES principals(id),
  delta      int NOT NULL,
  kind       text NOT NULL CHECK (kind IN ('earn','reversal','spend','adjust')),
  todo_id    uuid,
  round      int,
  request_id uuid,
  label      text NOT NULL,
  by_id      uuid REFERENCES principals(id),
  at         timestamptz NOT NULL
);
CREATE INDEX kids_points_child ON kids_points (child_id, id DESC);
CREATE UNIQUE INDEX kids_points_once ON kids_points (todo_id, child_id, round, kind) WHERE todo_id IS NOT NULL;
CREATE UNIQUE INDEX kids_points_spend ON kids_points (request_id) WHERE request_id IS NOT NULL;
