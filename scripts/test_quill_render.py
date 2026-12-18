import unittest
from unittest.mock import patch
from copy import deepcopy

from quill_render import Stop, check_idle, check_page, check_render, inside


class QuillRenderTest(unittest.TestCase):
    def test_queued_job_has_no_worker_but_is_running(self):
        with patch('quill_render.cli', side_effect=[{'count': 0}, {'count': 1}]) as call:
            with self.assertRaisesRegex(Stop, 'JOB_BUSY'):
                check_idle('fixture')
            call.assert_called_with('fixture', 'jobs', 'list', '--status', 'running')

    def setUp(self):
        self.binding = dict(generation=12, tabId=15, windowId=20, actualAuthUser=1)
        self.page = dict(**self.binding, alive=True, userCount=0, respCount=0, modelCount=0,
                         diagnostics=dict(quill=True, taskSelected=True, chatSelected=False, editorLength=0,
                                          documentFocused=False, dialogs=0, previews=0, readyState='complete',
                                          visibility='hidden', scheduling={'failedScripts': 0},
                                          nativeRender={'mount': 1, 'startMs': 3200}, paint={'nowMs': 9600}))

    def test_only_original_empty_worker(self):
        check_page(self.page, self.binding)
        for field in [*self.binding, 'userCount', 'respCount', 'modelCount', 'chatId', 'captcha', 'signedOut']:
            with self.subTest(field=field), self.assertRaises(Stop):
                check_page(dict(self.page, **{field: 7}), self.binding)
        for field in ['editorLength', 'documentFocused', 'dialogs', 'previews']:
            with self.subTest(field=field), self.assertRaises(Stop):
                check_page(dict(self.page, diagnostics=dict(self.page['diagnostics'], **{field: 1})), self.binding)

    def test_actual_render_and_return_to_minimized_required(self):
        before = self.page['diagnostics']
        visible = deepcopy(before)
        visible.update(visibility='visible', paint=dict(nowMs=12000, timelineMs=11990, contentMs=10500))
        visible['nativeRender'].update(frameMs=10100, resizeMs=10120, intersectionMs=10140, intersecting=True)
        after = dict(deepcopy(visible), visibility='hidden')
        check_render(before, visible, after)
        for side, key, value in [(1, 'frameMs', None), (1, 'resizeMs', None), (1, 'intersectionMs', None),
                                 (1, 'intersecting', False), (2, 'mount', 2), (2, 'startMs', 4300)]:
            samples = deepcopy([before, visible, after])
            samples[side]['nativeRender'][key] = value
            with self.subTest(key=key), self.assertRaises(Stop):
                check_render(*samples)
        for field, value in [('visibility', 'visible'), ('editorLength', 10), ('taskSelected', False),
                             ('paint', {'contentMs': None}), ('scheduling', {'failedScripts': 1})]:
            with self.subTest(field=field), self.assertRaises(Stop):
                check_render(before, visible, dict(after, **{field: value}))

    def test_no_primary_screen_overlap(self):
        self.assertTrue(inside((10, -950, 1300, -30), (0, -1080, 1920, 0)))
        self.assertFalse(inside((10, -950, 1300, 1), (0, -1080, 1920, 0)))
        self.assertFalse(inside((10, -10, 5, 0), (0, -1080, 1920, 0)))

    def test_idle_and_page_fallbacks_do_not_prove_paint(self):
        before = self.page['diagnostics']
        visible = deepcopy(before)
        visible.update(visibility='visible', paint=dict(nowMs=19000, timelineMs=0, contentMs=None))
        visible['nativeRender'].update(idleMs=3202, frameMs=None, resizeMs=None, intersectionMs=None)
        visible['scheduling'].update(rafNative=0, rafFallback=83)
        with self.assertRaisesRegex(Stop, 'QUILL_RENDER_PENDING'):
            check_render(before, visible, dict(visible, visibility='hidden'))


if __name__ == '__main__':
    unittest.main()
