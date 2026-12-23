/*
Copyright (c) 2018-2026 Splunk Inc. All rights reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

/*
Package app owns the reconcile loop for the App CR (apps.splunk.com/v1alpha1).
It resolves the referenced AppSource and target, resolves and verifies the
package through pkg/appmanagement/providers, hands installation to the App
Framework engine, and uninstalls the app from target pods on deletion.

Package cache filenames hash the opaque provider ETag without changing the
revision stored in status. Old raw-ETag cache filenames are ignored; packages
are downloaded again using the shared hashed filename.

Verification limits compressed packages to 1 GiB, expanded archive data to 4 GiB,
and default/app.conf to 1 MiB. Reads honor reconcile cancellation; failed or
cancelled downloads are removed instead of being reused by the scheduler.
Packages must contain a single top-level app folder with default/app.conf.
The verified folder is saved in status before installation starts so finalization
can find and remove the app even after the operator restarts during installation.
*/
package app
