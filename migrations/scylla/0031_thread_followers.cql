ALTER TABLE messages ADD followers set<uuid>;
ALTER TABLE messages ADD unfollowed set<uuid>;
