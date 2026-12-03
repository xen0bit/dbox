import unittest

from app.routes import orders, products, users


class RoutesTest(unittest.TestCase):
    def test_users(self):
        self.assertEqual(len(users.list_users()["items"]), 2)
        self.assertEqual(users.get_user(1)["name"], "ana")

    def test_missing(self):
        self.assertEqual(orders.get_order(99)[1], 404)

    def test_products(self):
        self.assertEqual(products.get_product(100)["price"], 9.5)


if __name__ == "__main__":
    unittest.main()
