package common

// Fork-only (抹茶公益站): remove the temporary files of the multipart forms a
// request parsed once the request has finished.
//
// multipart.Reader.ReadForm keeps parts beyond the memory limit
// (MAX_FILE_DOWNLOAD_MB) in temporary files. net/http removes them only for
// the form of the *http.Request it served, and the request-id middleware
// replaces c.Request, so forms parsed by ParseMultipartFormReusable (audio
// token counting, the audio adaptor, image edit validation) and by
// c.MultipartForm() stayed in the temporary directory forever.
// ParseMultipartFormReusable now records each form, and BodyStorageCleanup
// calls RemoveMultipartForms when the request ends; removing a form twice is
// harmless, so call sites that already defer RemoveAll are unaffected.

import (
	"mime/multipart"

	"github.com/gin-gonic/gin"
)

const contextKeyParsedMultipartForms = "matcha_parsed_multipart_forms"

func trackMultipartForm(c *gin.Context, form *multipart.Form) {
	if c == nil || form == nil {
		return
	}
	forms, _ := c.Get(contextKeyParsedMultipartForms)
	tracked, _ := forms.([]*multipart.Form)
	c.Set(contextKeyParsedMultipartForms, append(tracked, form))
}

// RemoveMultipartForms deletes the temporary files of every multipart form the
// request parsed, including c.Request.MultipartForm.
func RemoveMultipartForms(c *gin.Context) {
	if c == nil {
		return
	}
	if forms, ok := c.Get(contextKeyParsedMultipartForms); ok {
		tracked, _ := forms.([]*multipart.Form)
		for _, form := range tracked {
			if err := form.RemoveAll(); err != nil {
				SysError(LogText("failed to remove multipart temporary files: %s", err.Error()))
			}
		}
		c.Set(contextKeyParsedMultipartForms, nil)
	}
	if c.Request != nil && c.Request.MultipartForm != nil {
		_ = c.Request.MultipartForm.RemoveAll()
	}
}
