# Inserts a row every 100 ms into a database in the bind mount and one in the named
# volume, committing each one, so a consistent copy always has rows and the live
# files are always changing.
import os
import sqlite3
import time


def open_db(path):
    db = sqlite3.connect(path)
    db.execute("CREATE TABLE IF NOT EXISTS ticks (id INTEGER PRIMARY KEY, at REAL NOT NULL)")
    db.commit()
    return db


dbs = [open_db("/data/app.db")]
# The volume starts root-owned; the fixture hands it to this user after startup.
certs_open = False
while True:
    if not certs_open and os.access("/certs", os.W_OK):
        dbs.append(open_db("/certs/app.db"))
        certs_open = True
    for db in dbs:
        db.execute("INSERT INTO ticks (at) VALUES (?)", (time.time(),))
        db.commit()
    time.sleep(0.1)
