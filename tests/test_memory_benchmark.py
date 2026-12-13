import importlib.util
import pathlib
import unittest

path = pathlib.Path(__file__).resolve().parents[1] / "scripts" / "memory_benchmark.py"
spec = importlib.util.spec_from_file_location("memory_benchmark", path)
benchmark = importlib.util.module_from_spec(spec)
spec.loader.exec_module(benchmark)


class SummaryTest(unittest.TestCase):
    def test_summarize_samples_separates_process_and_children(self):
        samples = [(100, 25), (80, 60), (120, 0)]
        self.assertEqual(benchmark.summarize(samples), {
            "samples": 3, "process_peak_kib": 120,
            "children_peak_kib": 60, "tree_peak_kib": 140,
        })

    def test_empty_samples_are_not_a_success(self):
        with self.assertRaises(ValueError):
            benchmark.summarize([])


if __name__ == "__main__":
    unittest.main()
