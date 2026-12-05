package remote

import (
	"io"
	"net/http"
	"path"

	"github.com/studio-b12/gowebdav"
)

type uploadWorker struct {
	client     *http.Client
	authorizer gowebdav.Authorizer
	baseURL    string
}

func (c *Client) newUploadWorker() (*uploadWorker, error) {
	authorizer, err := newAuthorizer(c.config)
	if err != nil {
		return nil, err
	}
	return &uploadWorker{
		client:     &http.Client{Transport: c.transport},
		authorizer: authorizer,
		baseURL:    gowebdav.FixSlash(c.config.BaseURL),
	}, nil
}

func (w *uploadWorker) Put(remotePath string, body io.Reader, contentLength int64) error {
	return w.do(http.MethodPut, remotePath, body, contentLength, func(status int) bool {
		return status == http.StatusOK ||
			status == http.StatusCreated ||
			status == http.StatusNoContent
	})
}

func (w *uploadWorker) Prepare(remotePath string) error {
	return w.do(http.MethodOptions, path.Dir(remotePath), nil, 0, func(status int) bool {
		return status >= 200 && status < 500
	})
}

func (w *uploadWorker) do(
	method, remotePath string,
	body io.Reader,
	contentLength int64,
	accept func(int) bool,
) error {
	auth, body := w.authorizer.NewAuthenticator(body)
	defer auth.Close()

	uri := gowebdav.PathEscape(gowebdav.Join(w.baseURL, remotePath))
	for {
		request, err := http.NewRequest(method, uri, body)
		if err != nil {
			return err
		}
		request.ContentLength = contentLength
		if err := auth.Authorize(w.client, request, remotePath); err != nil {
			return err
		}
		response, err := w.client.Do(request)
		if err != nil {
			return err
		}
		redo, verifyErr := auth.Verify(w.client, response, remotePath)
		if verifyErr != nil {
			_ = response.Body.Close()
			return verifyErr
		}
		if redo {
			_ = response.Body.Close()
			body, err = request.GetBody()
			if err != nil {
				return err
			}
			continue
		}
		defer response.Body.Close()
		if !accept(response.StatusCode) {
			return gowebdav.NewPathError(method, remotePath, response.StatusCode)
		}
		return nil
	}
}
