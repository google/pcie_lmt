"""Module extensions for non-module dependencies."""

load("@bazel_tools//tools/build_defs/repo:git.bzl", "git_repository")

def _non_module_deps_impl(ctx):
    _ = ctx  # Unused but required by caller

    # ocpdiag
    git_repository(
        name = "ocpdiag",
        build_file = "@pcie_lmt//:result_proto.BUILD",
        commit = "7f38c4d",
        remote = "https://github.com/opencomputeproject/ocp-diag-core-cpp",
        patch_cmds = [
            "rm -f ocpdiag/core/results/data_model/BUILD",
            "rm -f ocpdiag/core/results/BUILD",
            "rm -f ocpdiag/core/BUILD",
            "rm -f ocpdiag/BUILD",
        ],
    )

non_module_deps = module_extension(
    implementation = _non_module_deps_impl,
)
