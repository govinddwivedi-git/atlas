package dataset

// SciFact is the BEIR SciFact archive. The checksum was measured on
// 2026-12-14 from the file served at URL; Download refuses a different file.
var SciFact = Source{
	Name:   "scifact",
	URL:    "https://public.ukp.informatik.tu-darmstadt.de/thakur/BEIR/datasets/scifact.zip",
	SHA256: "536e14446a0ba56ed1398ab1055f39fe852686ecad24a6306c80c490fa8e0165",
}

// Source describes a downloadable dataset archive.
type Source struct {
	Name   string
	URL    string
	SHA256 string
}
