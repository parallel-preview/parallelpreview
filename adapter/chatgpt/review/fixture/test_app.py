import json
import unittest
from urllib.error import HTTPError
from urllib.request import urlopen


class ReviewAppTests(unittest.TestCase):
    def test_page_title_and_language(self):
        with urlopen("http://127.0.0.1:8080/") as response:
            html = response.read().decode()
            self.assertEqual(response.status, 200)
            self.assertIn("<title>Hello ParallelPreview</title>", html)
            self.assertIn('<html lang="en">', html)

    def test_health(self):
        with urlopen("http://127.0.0.1:8080/health") as response:
            self.assertEqual(json.load(response), {"status": "ok", "app": "plugin-review"})

    def test_missing_page(self):
        with self.assertRaises(HTTPError) as context:
            urlopen("http://127.0.0.1:8080/no-such-page")
        self.assertEqual(context.exception.code, 404)


if __name__ == "__main__":
    unittest.main(verbosity=2)
