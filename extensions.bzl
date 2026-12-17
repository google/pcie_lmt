"""Module extensions for non-module dependencies."""

load("@bazel_tools//tools/build_defs/repo:http.bzl", "http_archive")

# If GitHub ever regenerates this commit's archive, the sha256 check fails and
# the pin needs to be renewed.
_OCPDIAG_COMMIT = "7f38c4d0e770ede1e36a8eef18a68c913c1b33ce"

def _non_module_deps_impl(ctx):
    _ = ctx  # Unused but required by caller

    # ocpdiag
    http_archive(
        name = "ocpdiag",
        build_file = "@pcie_lmt//:result_proto.BUILD",
        patch_cmds = [
            "rm -f ocpdiag/core/results/data_model/BUILD",
            "rm -f ocpdiag/core/results/BUILD",
            "rm -f ocpdiag/core/BUILD",
            "rm -f ocpdiag/BUILD",
        ],
        sha256 = "9487786271b362ea2aa17de15eda31a06f6721fa107ae7446f693a817cec3a57",
        strip_prefix = "ocp-diag-core-cpp-" + _OCPDIAG_COMMIT,
        urls = ["https://github.com/opencomputeproject/ocp-diag-core-cpp/archive/%s.tar.gz" % _OCPDIAG_COMMIT],
    )

non_module_deps = module_extension(
    implementation = _non_module_deps_impl,
)
