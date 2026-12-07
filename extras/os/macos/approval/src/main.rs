use std::{env, ffi::CString, fs, io::{self, Read, Write}, os::unix::fs::{DirBuilderExt, MetadataExt, OpenOptionsExt}, path::{Path, PathBuf}, process::{Command, ExitStatus, Stdio}, thread, time::{Duration, Instant}};

const APP: &str = "GPTAdmin Approval.app";
const PAM: &str = "/etc/pam.d/sudo_local";
const APPROVAL_SECONDS: i32 = 90;
extern "C" { fn geteuid() -> u32; }
#[cfg(target_os = "macos")]
extern "C" { fn approval_prompt(details: *const std::ffi::c_char, seconds: i32) -> i32; fn approval_menu() -> i32; }

#[derive(Debug, Clone)]
struct Request { reason: String, argv: Vec<String> }
impl Request {
    fn parse(args: &[String]) -> Result<Self, String> {
        if args.len() < 4 || args[0] != "--reason" || args[2] != "--" { return Err("expected --reason TEXT -- /absolute/program [args...]".into()); }
        let reason = args[1].clone();
        let argv = args[3..].to_vec();
        if reason.trim().is_empty() || reason.len() > 1024 || !Path::new(&argv[0]).is_absolute() || argv[0].ends_with('/') || argv.len() > 256 || argv.iter().map(|s|s.len()+1).sum::<usize>() > 16384 { return Err("invalid reason or command (absolute executable, max 16 KiB, 256 args)".into()); }
        Ok(Self { reason, argv })
    }
    fn display(&self) -> String {
        let mut out = format!("Причина запроса: {:?}\n\nПользователь: root\nРабочий каталог: /\n\nИсполняемый файл: {:?}\n", self.reason, self.argv[0]);
        for (i,arg) in self.argv.iter().enumerate().skip(1) { out.push_str(&format!("argv[{i}] = {arg:?}\n")); }
        out.push_str("\nАргументы показаны с экранированием, без интерпретации оболочкой. Если запускается shell или скрипт, он может выполнять дополнительные действия."); out
    }
    fn cli(&self) -> Vec<String> { let mut v=vec!["--reason".into(), self.reason.clone(), "--".into()]; v.extend(self.argv.clone()); v }
}
fn uid() -> u32 { unsafe { geteuid() } }
fn console_uid() -> Result<u32, String> {
    let out=Command::new("/usr/bin/stat").args(["-f", "%u", "/dev/console"]).output().map_err(|e|e.to_string())?;
    if !out.status.success() {return Err("cannot determine console user".into());}
    let n=String::from_utf8_lossy(&out.stdout).trim().parse::<u32>().map_err(|_|"invalid console UID")?;
    if n < 501 { return Err("no logged-in graphical user".into()); } Ok(n)
}
fn confirm(req:&Request) -> Result<(),String> {
    if uid() != console_uid()? {return Err("approval requires logged-in GUI user".into());}
    #[cfg(target_os="macos")]
    {
        let text=CString::new(req.display()).map_err(|_|"invalid text")?;
        let result=unsafe { approval_prompt(text.as_ptr(), APPROVAL_SECONDS) };
        if result != 0 {return Err(if result==1 {"approval cancelled or expired"} else {"Touch ID unavailable or failed"}.into());}
        if uid()!=console_uid()? {return Err("console user changed during approval".into());}
        Ok(())
    }
    #[cfg(not(target_os="macos"))]
    { let _=req; Err("requires macOS".into()) }
}
fn safe_command(program:&str)->Command {
    let mut c=Command::new(program); c.env_clear().env("PATH","/usr/bin:/bin:/usr/sbin:/sbin").current_dir("/").stdin(Stdio::null()); c
}
fn status_code(s:ExitStatus)->i32 {s.code().unwrap_or(125)}
fn timeout_wait(mut child:std::process::Child, seconds:u64)->Result<ExitStatus,String>{
    let deadline=Instant::now()+Duration::from_secs(seconds);
    loop {if let Some(s)=child.try_wait().map_err(|e|e.to_string())? {return Ok(s);} if Instant::now()>=deadline {let _=child.kill();let _=child.wait();return Err("approval expired; command not run".into());} thread::sleep(Duration::from_millis(100));}
}
fn executable()->Result<PathBuf,String>{env::current_exe().and_then(fs::canonicalize).map_err(|e|e.to_string())}
fn bundle(exe:&Path)->Result<PathBuf,String>{let p=exe.parent().and_then(Path::parent).and_then(Path::parent).ok_or("not an application bundle")?; if p.extension().and_then(|s|s.to_str())!=Some("app") {return Err("not an application bundle".into());} Ok(p.to_owned())}
fn protected(exe:&Path)->Result<(),String>{
    // Never use a user-writable executable as the root approval helper.
    let required=Path::new("/Library/PrivilegedHelperTools/com.bezrabotnyi.gptadmin-approval.app");
    if bundle(exe)?!=required {return Err("root mode requires the protected system installation".into());}
    for p in exe.ancestors(){let m=fs::symlink_metadata(p).map_err(|e|e.to_string())?; if m.uid()!=0 || m.mode()&0o022!=0 || m.file_type().is_symlink(){return Err(format!("untrusted path: {}",p.display()));}}
    Ok(())
}
fn root_request(req:&Request)->Result<i32,String>{
    let exe=executable()?;protected(&exe)?;
    let owner=console_uid()?;
    let child=safe_command("/bin/launchctl").arg("asuser").arg(owner.to_string()).args(["/usr/bin/sudo","-u"]).arg(format!("#{owner}")).args(["-H","--"]).arg(exe).arg("--gui-confirm").args(req.cli()).spawn().map_err(|e|e.to_string())?;
    let s=timeout_wait(child,(APPROVAL_SECONDS+15) as u64)?; if !s.success(){return Err(format!("approval failed: {}",status_code(s)));}
    if console_uid()?!=owner{return Err("console user changed".into());}
    let mut command=safe_command(&req.argv[0]);command.env("HOME","/var/root").env("USER","root").env("LOGNAME","root").args(&req.argv[1..]);
    command.status().map(status_code).map_err(|e|e.to_string())
}
fn private_dir()->Result<PathBuf,String>{
    let mut nonce=[0u8;16]; fs::File::open("/dev/urandom").and_then(|mut f|f.read_exact(&mut nonce)).map_err(|e|e.to_string())?;
    let hex=nonce.iter().map(|b|format!("{b:02x}")).collect::<String>();
    let p=PathBuf::from(format!("/private/tmp/gptadmin-approval-{}-{hex}",uid()));
    fs::DirBuilder::new().mode(0o700).create(&p).map_err(|e|e.to_string())?; Ok(p)
}
fn validate_private_dir(p:&Path)->Result<(),String>{
    let expected=format!("gptadmin-approval-{}-",uid());
    if p.parent()!=Some(Path::new("/private/tmp")) || !p.file_name().and_then(|s|s.to_str()).map(|s|s.starts_with(&expected)&&s.len()==expected.len()+32&&s[expected.len()..].bytes().all(|b|b.is_ascii_hexdigit())).unwrap_or(false) {return Err("invalid receipt directory".into());}
    let m=fs::symlink_metadata(p).map_err(|e|e.to_string())?;if !m.is_dir() || m.uid()!=uid() || m.mode()&0o077!=0{return Err("insecure receipt directory".into());} Ok(())
}
fn new_file(p:&Path)->io::Result<fs::File>{fs::OpenOptions::new().write(true).create_new(true).mode(0o600).open(p)}
fn receipt(p:&Path, code:i32, message:&str)->Result<(),String>{
    let mut f=new_file(&p.join("receipt")).map_err(|e|e.to_string())?;writeln!(f,"{code}\n{message}").map_err(|e|e.to_string())
}
fn pam_enabled()->bool {fs::read_to_string(PAM).map(|s|s.lines().any(|l|{let v=l.split_whitespace().collect::<Vec<_>>();v.first()==Some(&"auth")&&v.get(2).map(|x|*x=="pam_tid.so"||x.ends_with("/pam_tid.so")).unwrap_or(false)})).unwrap_or(false)}
fn gui_run(p:&Path, req:&Request)->Result<i32,String>{
    if uid()==0{return Err("GUI executor cannot run as root".into());} validate_private_dir(p)?;
    if !pam_enabled(){receipt(p,126,"Touch ID for sudo is not enabled. Root command not run.")?;return Ok(126);}
    if let Err(e)=confirm(req){receipt(p,126,&e)?;return Ok(126);}
    let out=new_file(&p.join("stdout")).map_err(|e|e.to_string())?;
    let err=new_file(&p.join("stderr")).map_err(|e|e.to_string())?;
    // Apple's own sudo/PAM grants privileges. No password is accepted or stored;
    // -k on this command ignores any previously cached authentication.
    let r=safe_command("/usr/bin/sudo").args(["-k","-S","-p","","-u","root","--"]).args(&req.argv).stdout(out).stderr(err).status();
    match r {Ok(s)=>{let code=status_code(s);receipt(p,code,"sudo finished")?;Ok(code)},Err(e)=>{receipt(p,125,&e.to_string())?;Ok(125)}}
}
fn user_request(req:&Request)->Result<i32,String>{
    if uid()!=console_uid()?{return Err("the SSH user is not the active console user".into());}
    let b=bundle(&executable()?)?;let p=private_dir()?;
    let s=Command::new("/usr/bin/open").args(["-n","-W","-a"]).arg(b).args(["--args","--gui-run"]).arg(&p).args(req.cli()).stdin(Stdio::null()).status().map_err(|e|e.to_string())?;
    if !s.success(){return Err(format!("could not launch GUI; receipt directory: {}",p.display()));}
    let r=fs::read_to_string(p.join("receipt")).map_err(|_|format!("no receipt; outcome unknown, do not retry blindly; {}",p.display()))?;
    let code=r.lines().next().and_then(|s|s.parse::<i32>().ok()).ok_or("invalid receipt")?;
    for (name,stderr) in [("stdout",false),("stderr",true)]{if let Ok(mut f)=fs::File::open(p.join(name)){if stderr {let _=io::copy(&mut f,&mut io::stderr());}else{let _=io::copy(&mut f,&mut io::stdout());}}}
    eprintln!("{}",r.lines().skip(1).collect::<Vec<_>>().join("\n"));let _=fs::remove_dir_all(&p);Ok(code)
}
fn menu_bar()->Result<i32,String>{
    if uid()==0 || uid()!=console_uid()? {return Err("menu requires the active graphical user".into());}
    #[cfg(target_os="macos")]
    { Ok(unsafe { approval_menu() }) }
    #[cfg(not(target_os="macos"))]
    { Err("requires macOS".into()) }
}
fn run()->Result<i32,String>{
    let args=env::args_os().skip(1).map(|s|s.into_string().map_err(|_|"arguments must be UTF-8".to_owned())).collect::<Result<Vec<_>,_>>()?;
    match args.first().map(String::as_str){
        None | Some("--menu-bar") => menu_bar(),
        Some("--request")=>{let req=Request::parse(&args[1..])?;if uid()==0{root_request(&req)}else{user_request(&req)}},
        Some("--gui-confirm")=>{confirm(&Request::parse(&args[1..])?)?;Ok(0)},
        Some("--gui-run") if args.len()>2=>gui_run(Path::new(&args[1]),&Request::parse(&args[2..])?),
        Some("--preview")=>{println!("{}",Request::parse(&args[1..])?.display());Ok(0)},
        Some("--version")=>{println!("gptadmin-approve 0.1.1");Ok(0)},
        _=>{eprintln!("{APP}\nUsage: gptadmin-approve --request --reason TEXT -- /absolute/program [args...]\n       gptadmin-approve --preview --reason TEXT -- /absolute/program [args...]");Ok(2)}
    }
}
fn main(){match run(){Ok(code)=>std::process::exit(code),Err(e)=>{eprintln!("GPTAdmin Approval: {e}");std::process::exit(126)}}}
#[cfg(test)]
mod tests{use super::*;
fn parse(a:&[&str])->Result<Request,String>{Request::parse(&a.iter().map(|s|s.to_string()).collect::<Vec<_>>())}
#[test] fn exact_argv(){let r=parse(&["--reason","repair","--","/bin/sh","-c","echo 'x';\nwhoami"]).unwrap();assert_eq!(r.argv[2],"echo 'x';\nwhoami");assert!(r.display().contains("\\nwhoami"));assert_eq!(Request::parse(&r.cli()).unwrap().argv,r.argv);}
#[test] fn rejects_relative(){assert!(parse(&["--reason","repair","--","sh"]).is_err());}
#[test] fn rejects_empty_reason(){assert!(parse(&["--reason"," ","--","/usr/bin/true"]).is_err());}
#[test] fn rejects_missing_separator(){assert!(parse(&["--reason","repair","/bin/sh","-c"]).is_err());}
#[test] fn no_control_char_in_preview(){let r=parse(&["--reason","x\u{1b}","--","/bin/echo","\r\n\t"]).unwrap();assert!(!r.display().contains('\u{1b}'));assert!(!r.display().contains('\r'));}
}
