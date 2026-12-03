-- Read-only API keys so the owner's assistant (Instinct) can read shop activity.
-- Only a SHA-256 hash of the key is stored. The key itself is shown once, at creation.

create table if not exists public.nw_api_keys (
  id bigint generated always as identity primary key,
  name text not null check (length(name) between 1 and 80),
  key_hash text not null unique,
  key_prefix text not null,
  show_contacts boolean not null default false,
  created_at timestamptz not null default now(),
  last_used_at timestamptz,
  revoked_at timestamptz
);

alter table public.nw_api_keys enable row level security;

comment on table public.nw_api_keys is
  'Read-only external API keys (hashed). Accessed only by the bridge service role.';
comment on column public.nw_api_keys.show_contacts is
  'When false the API masks customer phone numbers, emails and street addresses.';
