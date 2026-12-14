// Copyright 2023 LiveKit, Inc.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package types

type RequestType string
type SourceType string
type EgressType string
type MimeType string
type Profile string
type OutputType string
type FileExtension string

const (
	// request types
	RequestTypeTemplate = "template"
	RequestTypeWeb      = "web"
	RequestTypeMedia    = "media"

	RequestTypeRoomComposite  = "room_composite"
	RequestTypeParticipant    = "participant"
	RequestTypeTrackComposite = "track_composite"
	RequestTypeTrack          = "track"

	// source types
	SourceTypeWeb SourceType = "web"
	SourceTypeSDK SourceType = "sdk"

	// egress types
	EgressTypeStream    EgressType = "stream"
	EgressTypeWebsocket EgressType = "websocket"
	EgressTypeFile      EgressType = "file"
	EgressTypeSegments  EgressType = "segments"
	EgressTypeImages    EgressType = "images"

	// input types
	MimeTypeAAC      MimeType = "audio/aac"
	MimeTypeOpus     MimeType = "audio/opus"
	MimeTypeRawAudio MimeType = "audio/x-raw"
	MimeTypeH264     MimeType = "video/h264"
	MimeTypeH265     MimeType = "video/h265"
	MimeTypeVP8      MimeType = "video/vp8"
	MimeTypeVP9      MimeType = "video/vp9"
	MimeTypeAV1      MimeType = "video/av1"
	MimeTypeJPEG     MimeType = "image/jpeg"
	MimeTypeRawVideo MimeType = "video/x-raw"
	MimeTypeMP3      MimeType = "audio/mpeg"
	MimeTypePCMU     MimeType = "audio/pcmu"
	MimeTypePCMA     MimeType = "audio/pcma"

	// video profiles
	ProfileBaseline Profile = "baseline"
	ProfileMain     Profile = "main"
	ProfileHigh     Profile = "high"

	// output types
	OutputTypeUnknownFile OutputType = ""
	OutputTypeRaw         OutputType = "audio/x-raw"
	OutputTypeOGG         OutputType = "audio/ogg"
	OutputTypeMP3         OutputType = "audio/mpeg"
	OutputTypeIVF         OutputType = "video/x-ivf"
	OutputTypeMP4         OutputType = "video/mp4"
	OutputTypeTS          OutputType = "video/mp2t"
	OutputTypeM4S         OutputType = "video/iso.segment"
	OutputTypeWebM        OutputType = "video/webm"
	OutputTypeJPEG        OutputType = "image/jpeg"
	OutputTypeRTMP        OutputType = "rtmp"
	OutputTypeSRT         OutputType = "srt"
	OutputTypeHLS         OutputType = "application/x-mpegurl"
	OutputTypeJSON        OutputType = "application/json"
	OutputTypeBlob        OutputType = "application/octet-stream"
	OutputTypeMCAP        OutputType = "application/mcap"

	// file extensions
	FileExtensionRaw  = ".raw"
	FileExtensionOGG  = ".ogg"
	FileExtensionMP3  = ".mp3"
	FileExtensionIVF  = ".ivf"
	FileExtensionMP4  = ".mp4"
	FileExtensionTS   = ".ts"
	FileExtensionM4S  = ".m4s"
	FileExtensionWebM = ".webm"
	FileExtensionM3U8 = ".m3u8"
	FileExtensionJPEG = ".jpeg"
	FileExtensionMCAP = ".mcap"

	Unknown = "unknown"
)

var (
	DefaultAudioCodecs = map[OutputType]MimeType{
		OutputTypeRaw:  MimeTypeRawAudio,
		OutputTypeOGG:  MimeTypeOpus,
		OutputTypeMP3:  MimeTypeMP3,
		OutputTypeMP4:  MimeTypeAAC,
		OutputTypeTS:   MimeTypeAAC,
		OutputTypeWebM: MimeTypeOpus,
		OutputTypeRTMP: MimeTypeAAC,
		OutputTypeSRT:  MimeTypeAAC,
		OutputTypeHLS:  MimeTypeAAC,
		OutputTypeMCAP: MimeTypeOpus,
	}

	DefaultVideoCodecs = map[OutputType]MimeType{
		OutputTypeIVF:  MimeTypeVP8,
		OutputTypeMP4:  MimeTypeH264,
		OutputTypeTS:   MimeTypeH264,
		OutputTypeWebM: MimeTypeVP8,
		OutputTypeRTMP: MimeTypeH264,
		OutputTypeSRT:  MimeTypeH264,
		OutputTypeHLS:  MimeTypeH264,
		OutputTypeMCAP: MimeTypeH264,
	}

	FileExtensions = map[FileExtension]struct{}{
		FileExtensionRaw:  {},
		FileExtensionOGG:  {},
		FileExtensionMP3:  {},
		FileExtensionIVF:  {},
		FileExtensionMP4:  {},
		FileExtensionTS:   {},
		FileExtensionM4S:  {},
		FileExtensionWebM: {},
		FileExtensionM3U8: {},
		FileExtensionJPEG: {},
		FileExtensionMCAP: {},
	}

	FileExtensionForOutputType = map[OutputType]FileExtension{
		OutputTypeRaw:  FileExtensionRaw,
		OutputTypeOGG:  FileExtensionOGG,
		OutputTypeMP3:  FileExtensionMP3,
		OutputTypeIVF:  FileExtensionIVF,
		OutputTypeMP4:  FileExtensionMP4,
		OutputTypeTS:   FileExtensionTS,
		OutputTypeM4S:  FileExtensionM4S,
		OutputTypeWebM: FileExtensionWebM,
		OutputTypeHLS:  FileExtensionM3U8,
		OutputTypeJPEG: FileExtensionJPEG,
		OutputTypeMCAP: FileExtensionMCAP,
	}

	CodecCompatibility = map[OutputType]map[MimeType]bool{
		OutputTypeRaw: {
			MimeTypeRawAudio: true,
		},
		OutputTypeOGG: {
			MimeTypeOpus: true,
		},
		OutputTypeIVF: {
			MimeTypeVP8: true,
			MimeTypeVP9: true,
			MimeTypeAV1: true,
		},
		OutputTypeMP4: {
			MimeTypeAAC:  true,
			MimeTypeOpus: true,
			MimeTypeH264: true,
			MimeTypeAV1:  true,
		},
		OutputTypeTS: {
			MimeTypeAAC:  true,
			MimeTypeOpus: true,
			MimeTypeH264: true,
		},
		OutputTypeWebM: {
			MimeTypeOpus: true,
			MimeTypeVP8:  true,
			MimeTypeVP9:  true,
			MimeTypeAV1:  true,
		},
		OutputTypeRTMP: {
			MimeTypeAAC:  true,
			MimeTypeH264: true,
		},
		OutputTypeSRT: {
			MimeTypeAAC:  true,
			MimeTypeH264: true,
		},
		OutputTypeHLS: {
			MimeTypeAAC:  true,
			MimeTypeH264: true,
		},
		OutputTypeMP3: {
			MimeTypeMP3:      true,
			MimeTypeOpus:     true,
			MimeTypeAAC:      true,
			MimeTypeRawAudio: true,
		},
		OutputTypeMCAP: {
			MimeTypeOpus: true,
			MimeTypeH264: true,
			MimeTypeH265: true,
			MimeTypeVP9:  true,
			MimeTypeAV1:  true,
		},
		OutputTypeUnknownFile: {
			MimeTypeAAC:  true,
			MimeTypeOpus: true,
			MimeTypeMP3:  true,
			MimeTypeH264: true,
			MimeTypeVP8:  true,
			MimeTypeVP9:  true,
			MimeTypeAV1:  true,
		},
	}

	AllOutputAudioCodecs = map[MimeType]bool{
		MimeTypeAAC:      true,
		MimeTypeOpus:     true,
		MimeTypeRawAudio: true,
		MimeTypeMP3:      true,
	}

	AllOutputVideoCodecs = map[MimeType]bool{
		MimeTypeH264: true,
	}

	AudioOnlyFileOutputTypes = []OutputType{
		OutputTypeOGG,
		OutputTypeMP4,
		OutputTypeMP3,
	}
	VideoOnlyFileOutputTypes = []OutputType{
		OutputTypeMP4,
	}
	AudioVideoFileOutputTypes = []OutputType{
		OutputTypeMP4,
	}

	TrackOutputTypes = map[MimeType]OutputType{
		MimeTypeOpus: OutputTypeOGG,
		MimeTypePCMU: OutputTypeOGG,
		MimeTypePCMA: OutputTypeOGG,
		MimeTypeH264: OutputTypeMP4,
		MimeTypeVP8:  OutputTypeWebM,
		MimeTypeVP9:  OutputTypeWebM,
		MimeTypeAV1:  OutputTypeMP4,
	}

	StreamOutputTypes = map[string]OutputType{
		"rtmp":   OutputTypeRTMP,
		"rtmps":  OutputTypeRTMP,
		"mux":    OutputTypeRTMP,
		"twitch": OutputTypeRTMP,
		"srt":    OutputTypeSRT,
		"ws":     OutputTypeRaw,
		"wss":    OutputTypeRaw,
	}
)

func GetOutputTypeCompatibleWithCodecs(types []OutputType, audioCodecs map[MimeType]bool, videoCodecs map[MimeType]bool) OutputType {
	for _, t := range types {
		if audioCodecs != nil && !IsOutputTypeCompatibleWithCodecs(t, audioCodecs) {
			continue
		}

		if videoCodecs != nil && !IsOutputTypeCompatibleWithCodecs(t, videoCodecs) {
			continue
		}

		return t
	}

	return OutputTypeUnknownFile
}

func IsOutputTypeCompatibleWithCodecs(ot OutputType, codecs map[MimeType]bool) bool {
	for k := range codecs {
		if CodecCompatibility[ot][k] {
			return true
		}
	}
	return false
}

func GetMapIntersection[K comparable](mapA map[K]bool, mapB map[K]bool) map[K]bool {
	res := make(map[K]bool)

	for k := range mapA {
		if mapB[k] {
			res[k] = true
		}
	}

	return res
}
