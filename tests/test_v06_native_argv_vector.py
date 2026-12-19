"""One V0.6 candidate vector, not a production codec or generic JCS test."""
import json
import unittest


class V06NativeArgvVector(unittest.TestCase):
    def test_exact_native_argv_bytes(self):
        args = {"argv": ["printf", "%s", "v06 <& café"]}
        canonical = '{"argv":["printf","%s","v06 <& café"]}'.encode("utf-8")
        self.assertEqual(json.dumps(args, ensure_ascii=False, separators=(",", ":"), sort_keys=True).encode("utf-8"), canonical)
        self.assertEqual(json.loads(canonical), args)


if __name__ == "__main__":
    unittest.main()
