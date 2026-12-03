# SPDX-FileCopyrightText: The RamenDR authors
# SPDX-License-Identifier: Apache-2.0

import pytest

from drenv import envfile

TEST_ENV = "envs/vm.yaml"


class Env:
    def __init__(self):
        self.prefix = "drenv-test-"
        with open(TEST_ENV) as f:
            env = envfile.load(f, name_prefix=self.prefix)
        self.profile = env["profiles"][0]["name"]


@pytest.fixture(scope="session")
def tmpenv():
    return Env()
