"""Team notes: a small app that shows what Haven gives every app.

- Who is signed in: the X-Haven-User header, set by Haven's router after login.
  The app has no login code of its own.
- Storage that survives redeploys: a SQLite file at HAVEN_SQLITE_PATH.
"""
import os
import sqlite3

from flask import Flask, g, redirect, request
from markupsafe import escape

app = Flask(__name__)
DB = os.environ.get("HAVEN_SQLITE_PATH", "notes.db")  # fallback for running it locally


def db():
    if "db" not in g:
        g.db = sqlite3.connect(DB)
        g.db.execute(
            "CREATE TABLE IF NOT EXISTS notes ("
            " id INTEGER PRIMARY KEY, text TEXT NOT NULL, author TEXT NOT NULL,"
            " created TEXT NOT NULL DEFAULT (datetime('now')))"
        )
    return g.db


@app.teardown_appcontext
def close_db(_exc):
    conn = g.pop("db", None)
    if conn is not None:
        conn.close()


def user():
    return request.headers.get("X-Haven-User", "someone")


@app.get("/")
def home():
    rows = db().execute("SELECT text, author, created FROM notes ORDER BY id DESC LIMIT 100").fetchall()
    # escape(): notes are user input; never put them in HTML raw.
    items = "".join(
        f"<li>{escape(text)} <small>by {escape(author)}, {escape(created)} UTC</small></li>"
        for text, author, created in rows
    )
    return f"""<!doctype html><meta charset="utf-8"><title>Team notes</title>
<body style="font:16px system-ui;max-width:36rem;margin:3rem auto;padding:0 1rem">
<h1>Team notes</h1><p>Signed in as <b>{escape(user())}</b></p>
<form method="post" action="/add"><input name="text" required maxlength="500" style="width:70%">
<button>Add</button></form><ul>{items or "<li>No notes yet.</li>"}</ul>"""


@app.post("/add")
def add():
    # Cross-site form posts never reach here: Haven's session cookie is
    # SameSite=Lax, so the router turns them away before the app sees them.
    text = request.form.get("text", "").strip()[:500]
    if text:
        conn = db()
        conn.execute("INSERT INTO notes (text, author) VALUES (?, ?)", (text, user()))  # parameters, not string building
        conn.commit()
    return redirect("/", code=303)


@app.get("/api/notes")
def api_notes():
    rows = db().execute("SELECT id, text, author, created FROM notes ORDER BY id DESC LIMIT 100").fetchall()
    return {"notes": [dict(zip(("id", "text", "author", "created"), r)) for r in rows]}
