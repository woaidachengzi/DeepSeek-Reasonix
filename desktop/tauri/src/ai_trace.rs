use std::io::Write;
use std::path::Path;
use tauri::State;
use tauri_plugin_dialog::DialogExt;

use crate::bridge::{BridgeSupervisor, SessionRequest};

fn encode_report(payload: &serde_json::Value) -> Result<Vec<u8>, String> {
    if payload
        .get("schemaVersion")
        .and_then(serde_json::Value::as_u64)
        != Some(1)
        || !payload
            .get("entries")
            .is_some_and(serde_json::Value::is_array)
    {
        return Err("AI diagnostic report is invalid; restart the local service and retry".into());
    }
    let bytes = serde_json::to_vec_pretty(payload).map_err(|error| error.to_string())?;
    if bytes.len() > 8 << 20 {
        return Err("AI diagnostic report exceeds the 8 MiB export limit".into());
    }
    Ok(bytes)
}

fn write_report(path: &Path, bytes: &[u8]) -> Result<(), String> {
    let parent = path.parent().ok_or("choose a writable export folder")?;
    let mut temporary = tempfile::NamedTempFile::new_in(parent)
        .map_err(|_| "cannot prepare AI log export; choose a writable folder")?;
    temporary
        .write_all(bytes)
        .and_then(|_| temporary.as_file().sync_all())
        .map_err(|_| "cannot write AI log export; check free space and retry")?;
    temporary
        .persist(path)
        .map_err(|_| "cannot save AI log export; choose a writable file")?;
    Ok(())
}

// Project an allowlist before crossing IPC. Neither conversation entries nor
// tool arguments from the diagnostic export can reach the timing panel.
#[derive(serde::Serialize, serde::Deserialize)]
pub struct ModelTimingView {
    stage: String,
    #[serde(default)]
    round: u64,
    #[serde(default)]
    request: u64,
    #[serde(default)]
    http_attempt: u32,
    elapsed_us: u64,
    request_bytes: Option<u64>,
    status: Option<u16>,
}

fn timing_rows(payload: serde_json::Value) -> Result<Vec<ModelTimingView>, String> {
    let rows = payload
        .get("recentModelTimings")
        .and_then(serde_json::Value::as_array)
        .ok_or("Model timings are unavailable; restart the local service and retry")?;
    if rows.len() > 256 {
        return Err("Model timing limit exceeded; refresh the session".into());
    }
    rows.iter()
        .map(|row| {
            serde_json::from_value(row.clone()).map_err(|_| {
                "Model timing data is invalid; restart the local service and retry".into()
            })
        })
        .collect()
}

#[tauri::command]
pub async fn model_request_timings(
    supervisor: State<'_, BridgeSupervisor>,
    request: SessionRequest,
) -> Result<Vec<ModelTimingView>, String> {
    timing_rows(supervisor.model_timings(request)?)
}

#[tauri::command]
pub async fn export_ai_trace(
    app: tauri::AppHandle,
    supervisor: State<'_, BridgeSupervisor>,
    request: SessionRequest,
    detailed: bool,
) -> Result<bool, String> {
    // Read through the authenticated bridge and its exact live session owner.
    // The renderer cannot supply file paths, arbitrary content or credentials.
    let session_id = request.session_id.clone();
    let mut payload = supervisor.ai_trace(request, detailed)?;
    let object = payload
        .as_object_mut()
        .ok_or("AI diagnostic report is not an object; restart the local service and retry")?;
    object.insert(
        "host".into(),
        serde_json::json!({
            "version": app.package_info().version.to_string(),
            "commit": env!("REASONIX_PREVIEW_COMMIT"),
            "dirty": env!("REASONIX_PREVIEW_DIRTY") == "1",
            "platform": std::env::consts::OS,
            "sessionId": session_id,
        }),
    );
    let bytes = encode_report(&payload)?;
    let (sender, receiver) = std::sync::mpsc::channel();
    app.dialog()
        .file()
        .add_filter("AI diagnostic JSON", &["json"])
        .set_file_name("reasonix-ai-diagnostics.json")
        .save_file(move |selection| {
            let _ = sender.send(selection);
        });
    let selected = tauri::async_runtime::spawn_blocking(move || {
        crate::receive_file_dialog_selection(receiver)
    })
    .await
    .map_err(|_| "file dialog task failed; select a file again")??;
    let Some(path) = crate::selected_theme_path(selected)? else {
        return Ok(false);
    };
    write_report(&path, &bytes)?;
    Ok(true)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn timing_projection_is_numeric_bounded_and_excludes_history() {
        let rows = timing_rows(serde_json::json!({
            "entries": [{"content":"private conversation"}],
            "recentModelTimings": [{"stage":"http_attempt","round":1,"request":2,
                "elapsed_us":42,"request_bytes":12345,"status":413,"private":"secret"}]
        }))
        .unwrap();
        let encoded = serde_json::to_string(&rows).unwrap();
        assert!(encoded.contains("12345"));
        assert!(encoded.contains("413"));
        assert!(!encoded.contains("private"));
        assert!(!encoded.contains("secret"));
        assert!(timing_rows(
            serde_json::json!({"recentModelTimings":[{"stage":"x","elapsed_us":-1}]})
        )
        .is_err());
        assert!(timing_rows(
            serde_json::json!({"recentModelTimings":vec![serde_json::json!({});257]})
        )
        .is_err());
        assert!(timing_rows(serde_json::json!({"entries":[]})).is_err());
    }

    #[test]
    fn bounded_report_and_atomic_destination() {
        assert!(encode_report(&serde_json::json!({"schemaVersion":2,"entries":[]})).is_err());
        assert!(encode_report(
            &serde_json::json!({"schemaVersion":1,"entries":["x".repeat(8 << 20)]})
        )
        .is_err());
        let bytes = encode_report(&serde_json::json!({"schemaVersion":1,"entries":[]})).unwrap();
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("trace.json");
        std::fs::write(&path, "old").unwrap();
        write_report(&path, &bytes).unwrap();
        assert_eq!(std::fs::read(path).unwrap(), bytes);
        assert!(write_report(&dir.path().join("missing/trace.json"), &bytes).is_err());
    }

    #[cfg(unix)]
    #[test]
    fn chosen_symlink_does_not_overwrite_target() {
        let dir = tempfile::tempdir().unwrap();
        let target = dir.path().join("original");
        let chosen = dir.path().join("trace.json");
        std::fs::write(&target, "keep").unwrap();
        std::os::unix::fs::symlink(&target, &chosen).unwrap();
        write_report(&chosen, b"{}").unwrap();
        assert_eq!(std::fs::read_to_string(target).unwrap(), "keep");
        assert_eq!(std::fs::read_to_string(chosen).unwrap(), "{}");
    }
}
