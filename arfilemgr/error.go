package arfilemgr

import "errors"

var (
	ErrService            = errors.New("operation failed")
	ErrDatabase           = errors.New("database operation failed")
	ErrFileCodeNotFound   = errors.New("file code not found")
	ErrFileUserMismatch   = errors.New("user ID does not match the file owner")
	ErrAlreadyDownloaded  = errors.New("file already downloaded")
	ErrFileExpired        = errors.New("file code has expired")
	ErrInvalidConfig      = errors.New("invalid file service configuration")
	ErrInvalidDirectory   = errors.New("invalid file directory")
	ErrInvalidExtension   = errors.New("invalid file extension")
	ErrInvalidManagedFile = errors.New("invalid managed file")
	ErrFileNotFound       = errors.New("physical file not found")
	ErrInvalidFileType    = errors.New("file must be a regular file")
	ErrSymlinkNotAllowed  = errors.New("symbolic links and junctions are not allowed")
	ErrFileAccess         = errors.New("file access failed")
	ErrInvalidFileCode    = errors.New("invalid generated file code")
)
