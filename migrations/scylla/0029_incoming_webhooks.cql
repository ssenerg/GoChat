ALTER TABLE bots ADD hook_channel uuid;

ALTER TABLE messages ADD author_name text;

ALTER TABLE replies ADD author_name text;
