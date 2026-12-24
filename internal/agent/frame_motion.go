package agent

// LookThumbnail shares the luminance samples already made at capture, so the
// session can tell a caret from a new page without decoding the image.
func (s *shownFrame) LookThumbnail() []byte { return s.Thumb }
