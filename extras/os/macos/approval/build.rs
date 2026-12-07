use std::{env, path::PathBuf, process::Command};
fn main() {
    println!("cargo:rerun-if-changed=src/approval.m");
    if env::var("CARGO_CFG_TARGET_OS").as_deref() != Ok("macos") { return; }
    let out = PathBuf::from(env::var_os("OUT_DIR").unwrap());
    assert!(Command::new("/usr/bin/xcrun").args(["clang", "-fobjc-arc", "-fblocks", "-Wall", "-Wextra", "-c", "src/approval.m", "-o"]).arg(out.join("approval.o")).status().unwrap().success());
    assert!(Command::new("/usr/bin/ar").arg("crs").arg(out.join("libapproval.a")).arg(out.join("approval.o")).status().unwrap().success());
    println!("cargo:rustc-link-search=native={}", out.display());
    println!("cargo:rustc-link-lib=static=approval");
    for framework in ["AppKit", "Foundation", "LocalAuthentication"] { println!("cargo:rustc-link-lib=framework={framework}"); }
}
