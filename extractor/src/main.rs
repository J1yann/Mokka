use std::{env, error::Error, sync::Arc};

use serde_json::{json, Value};
use strawcore_core::{
    downloader::ReqwestDownloader,
    stream::{DeliveryMethod, StreamInfo, StreamType},
    youtube::{linkhandler::search::SearchFilter, search_extractor, stream_extractor},
    NewPipe,
};

fn extract(command: &str, input: &str) -> Result<Value, Box<dyn Error>> {
    match command {
        "search" => {
            let result = search_extractor::search(input, SearchFilter::Videos)?
                .videos
                .into_iter()
                .find(|item| item.stream_type == Some(StreamType::VideoStream))
                .ok_or("No matching video found")?;
            Ok(
                json!({"url": result.url, "title": result.name, "artist": result.uploader_name, "duration_seconds": result.duration_seconds}),
            )
        }
        "alternates" => {
            let info = search_extractor::search(input, SearchFilter::Videos)?;
            Ok(json!(info
                .videos
                .into_iter()
                .filter(|item| item.stream_type == Some(StreamType::VideoStream))
                .take(16)
                .map(|item| json!({
                    "url": item.url, "title": item.name, "artist": item.uploader_name,
                    "duration_seconds": item.duration_seconds
                }))
                .collect::<Vec<_>>()))
        }
        "resolve" | "resolve-visionos" => {
            let options = stream_extractor::ExtractOptions {
                fetch_visionos_client: command == "resolve-visionos",
                ..Default::default()
            };
            let info = stream_extractor::stream_info_with(input, options)?;
            let stream = playable_url(&info).ok_or("No playable stream found")?;
            Ok(json!({
                "url": stream,
                "title": info.name,
                "artist": info.uploader_name,
                "duration_seconds": info.duration_seconds
            }))
        }
        _ => Err("Expected search, alternates, resolve, or resolve-visionos".into()),
    }
}

fn playable_url(info: &StreamInfo) -> Option<&str> {
    info.audio_streams
        .iter()
        .find(|stream| {
            !stream.is_descriptive
                && matches!(
                    stream.delivery,
                    DeliveryMethod::Progressive | DeliveryMethod::Dash
                )
        })
        .map(|stream| &stream.url)
        .or_else(|| {
            info.video_streams
                .iter()
                .find(|stream| !stream.video_only && stream.delivery == DeliveryMethod::Progressive)
                .map(|stream| &stream.url)
        })
        .or(info.hls_manifest_url.as_ref())
        .map(String::as_str)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hls_is_a_fallback_when_direct_streams_are_missing() {
        let mut info = StreamInfo::default();
        assert_eq!(playable_url(&info), None);
        let playlist = "https://manifest.googlevideo.com/api/manifest/hls_playlist/index.m3u8";
        info.hls_manifest_url = Some(playlist.to_owned());
        assert_eq!(playable_url(&info), Some(playlist));
    }
}

fn main() -> Result<(), Box<dyn Error>> {
    let mut args = env::args().skip(1);
    let command = args.next().ok_or("Missing command")?;
    let input = args.next().ok_or("Missing input")?;
    NewPipe::init(Arc::new(ReqwestDownloader::new()?));
    println!("{}", extract(&command, &input)?);
    Ok(())
}
