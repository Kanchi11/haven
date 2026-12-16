from flask import Flask, request
from markupsafe import escape

app = Flask(__name__)
notes = []  # in memory: cleared on every redeploy until M3 adds app databases


@app.get("/")
def home():
    items = "".join(f"<li>{escape(n)}</li>" for n in notes)  # escape: notes are user input
    return f"<h1>Team notes (Haven example)</h1><ul>{items}</ul>"


@app.post("/add")
def add():
    notes.append(request.form.get("text", ""))
    return {"count": len(notes)}
