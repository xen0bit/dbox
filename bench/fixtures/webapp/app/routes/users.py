"""Routes for /users."""

from app import db

PREFIX = "/users"


def list_users():
    return {"items": db.rows("users")}


def get_user(id):
    item = db.row("users", id)
    if item is None:
        return {"error": "not found"}, 404
    return item
