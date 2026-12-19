"""Compatibility fixture for existing single-row test pages."""
from tools.channel_git_repository import ChannelGitRepository


class LocalHeadStore(ChannelGitRepository):
    def __init__(self, path):
        super().__init__(path, page_size=1)
