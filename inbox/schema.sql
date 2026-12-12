-- messages/inbox's table (amendment A8, ADR 0008). Copy it into one of the
-- app's migrations: the migrations stay the app's (neozp D17).

create table inbox (
    id            bigint generated always as identity primary key,
    receiver_type text        not null check (receiver_type <> '' and octet_length(receiver_type) <= 200),
    receiver_id   text        not null check (receiver_id <> '' and octet_length(receiver_id) <= 200),
    kind          text        not null check (kind <> '' and octet_length(kind) <= 200),
    data          jsonb       not null,
    -- The channels (messages.Email, SMS, Push) still to be relayed.
    relay         integer     not null default 0 check (relay >= 0),
    at            timestamptz not null,
    read_at       timestamptz
);

create index inbox_receiver on inbox (receiver_type, receiver_id, id desc);
create index inbox_unread on inbox (receiver_type, receiver_id) where read_at is null;
create index inbox_relay on inbox (id) where relay <> 0;
