import unittest

from scripts.recovery_canonical_scope import require_target_mapping


class RecoveryCanonicalScopeTest(unittest.TestCase):
    def test_only_exact_unique_target_mapping_is_admitted(self):
        project = '/repo/.git'
        target = {'fleetDir': '/fleet', 'unit': 'gptadmin-node@node-100.service'}
        mapping = {'project': project, 'deployment_target': target, 'resource_ref': 'r', 'revision': 1}
        self.assertEqual(require_target_mapping([mapping], project, target), mapping)
        for mappings in ([], [{**mapping, 'deployment_target': None}],
                         [{**mapping, 'deployment_target': {**target, 'unit': 'other.service'}}],
                         [mapping, mapping], [{**mapping, 'revision': 0}]):
            with self.subTest(mappings=mappings), self.assertRaises(ValueError):
                require_target_mapping(mappings, project, target)
